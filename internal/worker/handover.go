package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefs"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/storage"
)

const (
	// cellCloseWait is how long a cell may take to close after the VM that had
	// it open ended.
	cellCloseWait = 20 * time.Second
	// handoverRetryWait is how long a step of a hand-over is asked again for,
	// as after a daemon restarted, before its move is given up or put off.
	handoverRetryWait = 10 * time.Second
	// A cell is copied ahead in up to preCopyRounds, until one copies no more
	// than preCopyEnough: some tenths of a second's worth.
	preCopyRounds = 4
	preCopyEnough = 32 << 20
)

// handoverOf is the hand-over m plans.
func handoverOf(m *pb.CellMove) cladefs.Handover {
	return cladefs.Handover{
		Secret: m.GetSecret(), Tenant: m.GetTenant(), Cell: m.GetCell(),
		Source: m.GetSourceIncarnation(), Target: m.GetTargetIncarnation(),
		SourceToken: m.GetSourceToken(), TargetToken: m.GetTargetToken(),
	}
}

// movedCell is a cell of a workspace that moves.
type movedCell struct {
	tenant, cell uint64
	// inBucket says it is kept in the bucket, placed on this node with token.
	inBucket bool
	token    uint64
}

// plan plans c's move from the cladefsd of incarnation source to target.
func (c movedCell) plan(source uint64, target *pb.MigrationTarget) (*pb.CellMove, error) {
	ref := cladefs.CellRef{Tenant: c.tenant, Cell: c.cell}
	h, err := cladefs.NewHandover(ref, source, target.GetCladefsIncarnation())
	if c.inBucket {
		h, err = cladefs.NewBucketHandover(ref, c.token, target.GetFencingToken())
	}
	if err != nil {
		return nil, err
	}
	return &pb.CellMove{
		Secret: h.Secret, Tenant: h.Tenant, Cell: h.Cell,
		SourceIncarnation: h.Source, TargetIncarnation: h.Target,
		SourceToken: h.SourceToken, TargetToken: h.TargetToken,
	}, nil
}

// plannedBy reports whether m, as yet unspent, moves c to target. The target
// of a cell in the bucket is any higher placement.
func (c movedCell) plannedBy(m *pb.CellMove, target *pb.MigrationTarget) bool {
	if len(m.GetSecret()) == 0 || m.GetTenant() != c.tenant || m.GetCell() != c.cell {
		return false
	}
	if c.inBucket {
		return m.GetSourceToken() == c.token && m.GetTargetToken() > c.token
	}
	return m.GetTargetIncarnation() == target.GetCladefsIncarnation()
}

// eachCell does do for all cells at once and joins what fails.
func eachCell(cells []*pb.CellMove, do func(*pb.CellMove) error) error {
	errs := make([]error, len(cells))
	var wg sync.WaitGroup
	for i, m := range cells {
		wg.Go(func() { errs[i] = do(m) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// offerCells closes those of cells that the target has not got yet and offers
// them to it.
func offerCells(ctx context.Context, st *cladefs.Store, cells []*pb.CellMove) error {
	return eachCell(cells, func(m *pb.CellMove) error {
		if m.Moved {
			return nil
		}
		return whileBusy(ctx, cellCloseWait, func() error {
			o, err := st.StartHandover(ctx, handoverOf(m))
			if err == nil {
				m.Offer = &pb.CellMoveOffer{Digest: o.Digest, Copy: o.Copy, Swaps: o.Swaps}
			}
			return err
		})
	})
}

// receiveCells takes cells, on the target, from the cladefsd at peer. Those
// that it already has stay as they are.
func receiveCells(ctx context.Context, st *cladefs.Store, cells []*pb.CellMove, peer string) error {
	mayPass := func(err error) bool { return !errors.Is(err, cladefs.ErrOfferEnded) }
	return eachCell(cells, func(m *pb.CellMove) error {
		return whileFailing(ctx, handoverRetryWait, mayPass, func() error {
			o := m.GetOffer()
			_, err := st.ReceiveHandover(ctx, handoverOf(m), peer, cladefs.Offer{Digest: o.GetDigest(), Copy: o.GetCopy(), Swaps: o.GetSwaps()})
			return err
		})
	})
}

// takeBackCells ends the offers of cells, so that each is either the source's
// again, its plan spent, or marked as moved. If it fails, that is open for
// some.
func takeBackCells(ctx context.Context, st *cladefs.Store, cells []*pb.CellMove) error {
	mayPass := func(err error) bool {
		return !errors.Is(err, storage.ErrExists) && !errors.Is(err, storage.ErrNotFound)
	}
	return eachCell(cells, func(m *pb.CellMove) error {
		if m.Moved || len(m.Secret) == 0 {
			return nil
		}
		err := whileFailing(ctx, handoverRetryWait, mayPass, func() error { return st.AbortHandover(ctx, handoverOf(m)) })
		switch {
		case errors.Is(err, storage.ErrExists):
			m.Moved = true
		case err == nil, errors.Is(err, storage.ErrNotFound): // deleted: what opens it next says so
			m.Secret, m.Offer = nil, nil
		default:
			return err
		}
		return nil
	})
}

// finishCells removes what the source still has of cells, all of which the
// target has.
func finishCells(ctx context.Context, st *cladefs.Store, cells []*pb.CellMove) error {
	return eachCell(cells, func(m *pb.CellMove) error {
		err := st.FinishHandover(ctx, handoverOf(m))
		if errors.Is(err, storage.ErrBusy) {
			return api.Errorf(api.CodeConflict, "cell %s has yet to move", cladefs.FormatCellID(m.Tenant, m.Cell))
		}
		return err
	})
}

// movedAway reports whether another node has some of w's cells. Call with e.mu
// held.
func (w *workspace) movedAway() bool {
	return slices.ContainsFunc(w.rec.GetMove(), (*pb.CellMove).GetMoved)
}

// cellsOf are the cells that move with w: its disk's, and its VM's memory.
// Call with e.mu held.
func (e *Engine) cellsOf(w *workspace) ([]movedCell, error) {
	b, id := e.cfg.VM, w.ws().Id
	ref, inBucket, ok := b.WorkspaceCell(id)
	if !ok {
		return nil, fmt.Errorf("workspace %s: %w", id, errNoWorkspaceCell)
	}
	cells := []movedCell{{tenant: ref.Tenant, cell: ref.Cell, inBucket: inBucket, token: w.ws().GetCladefsCell().GetFencingToken()}}
	if s := w.rec.GetSuspended(); s != nil {
		return append(cells, movedCell{tenant: s.MemoryCell.GetTenant(), cell: s.MemoryCell.GetCell()}), nil
	}
	if inst := b.Manager().Get(id); inst != nil {
		if tenant, cell, ok := cladefs.ParseCellID(inst.MemoryCell); ok {
			cells = append(cells, movedCell{tenant: tenant, cell: cell})
		}
	}
	return cells, nil
}

// planMove records how w's cells are to go to target, before anything is done
// by it, and returns that.
func (e *Engine) planMove(w *workspace, target *pb.MigrationTarget) ([]*pb.CellMove, error) {
	source := e.cfg.VM.link.Incarnation()
	e.mu.Lock()
	defer e.mu.Unlock()
	cells, err := e.cellsOf(w)
	if err != nil {
		return nil, err
	}
	move := make([]*pb.CellMove, 0, len(cells))
	for _, c := range cells {
		i := slices.IndexFunc(w.rec.Move, func(m *pb.CellMove) bool { return c.plannedBy(m, target) })
		if i >= 0 {
			move = append(move, w.rec.Move[i])
			continue
		}
		if slices.ContainsFunc(w.rec.Move, func(m *pb.CellMove) bool { return m.Moved && m.Cell == c.cell && m.Tenant == c.tenant }) {
			return nil, api.Errorf(api.CodeConflict, "workspace %s has moved in part to another node than the one named", w.ws().Id)
		}
		m, err := c.plan(source, target)
		if err != nil {
			return nil, err
		}
		move = append(move, m)
	}
	return cloneAll(move), e.saveMoveLocked(w, move)
}

// saveMoveLocked records how far w's move got. What follows must not be done
// if it cannot. Call with e.mu held.
func (e *Engine) saveMoveLocked(w *workspace, move []*pb.CellMove) error {
	w.rec.Move = cloneAll(move)
	if !e.saveWorkspace(w, change{what: "moving"}) {
		return api.Errorf(api.CodeInternal, "could not record the move of workspace %s on this node", w.ws().Id)
	}
	return nil
}

func cloneAll(cells []*pb.CellMove) []*pb.CellMove {
	out := make([]*pb.CellMove, len(cells))
	for i, m := range cells {
		out[i] = clone(m)
	}
	return out
}
