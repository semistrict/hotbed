package cladefs

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
)

// Handover is a plan to move one closed ephemeral cell, with what it holds,
// from the host of one cladefsd to that of another, which copies it from there
// and not through the bucket. Both take part by the same plan, so keep it from
// before StartHandover until the move is over.
//
// Whoever has the secret can take the cell: a Handover prints without it.
type Handover struct {
	Secret       []byte
	Tenant, Cell uint64
	// The incarnations of the two cladefsds (Store.Incarnation). A host that
	// lost its disk has another, and takes no part in the plan.
	Source, Target uint64
}

// NewHandover plans to move cell from the cladefsd of incarnation source to
// the one of target. An aborted plan is spent: make a new one to try again.
func NewHandover(cell CellRef, source, target uint64) (Handover, error) {
	if cell.Cell == 0 || source == 0 || target == 0 || source == target {
		return Handover{}, fmt.Errorf("cladefs: no hand-over of cell %d/%d from host %d to host %d", cell.Tenant, cell.Cell, source, target)
	}
	h := Handover{Secret: make([]byte, 32), Tenant: cell.Tenant, Cell: cell.Cell, Source: source, Target: target}
	_, _ = rand.Read(h.Secret) // never fails
	return h, nil
}

func (h Handover) String() string {
	return fmt.Sprintf("hand-over of cell %s from host %d to host %d", FormatCellID(h.Tenant, h.Cell), h.Source, h.Target)
}

func (h Handover) GoString() string     { return h.String() }
func (h Handover) LogValue() slog.Value { return slog.StringValue(h.String()) }

func (h Handover) plan() *cladefsdv1.CellHandover {
	return &cladefsdv1.CellHandover{
		Secret: h.Secret,
		Tenant: h.Tenant,
		Cells:  []*cladefsdv1.HandoverCell{{Cell: h.Cell, SourceIncarnation: h.Source, TargetIncarnation: h.Target}},
	}
}

// StartHandover reserves h's cell for its target, on the source: it opens on
// neither host until the target has received it or AbortHandover took it back.
// The cell must be closed. The digests it returns are for ReceiveHandover.
func (s *Store) StartHandover(ctx context.Context, h Handover) (digests [][]byte, err error) {
	resp, err := s.api.StartCellHandover(ctx, &cladefsdv1.StartCellHandoverRequest{Plan: h.plan()})
	if err != nil {
		return nil, mapErr("start "+h.String(), err)
	}
	return resp.GetDigests(), nil
}

// ReceiveHandover copies h's cell from the source, whose cladefsd listens for
// others at peer, and takes it, on the target. It can be asked again. When it
// fails the cell may still have been taken: only AbortHandover tells.
func (s *Store) ReceiveHandover(ctx context.Context, h Handover, peer string, digests [][]byte) (transferred uint64, err error) {
	resp, err := s.api.ReceiveCellHandover(ctx, &cladefsdv1.ReceiveCellHandoverRequest{Plan: h.plan(), Peer: peer, Digests: digests})
	if err != nil {
		return 0, mapErr("receive "+h.String(), err)
	}
	return resp.GetTransferredBytes(), nil
}

// AbortHandover ends h on its source, when it failed or it is not known what
// became of it. The cell is the source's again if it returns nil, and the
// target's if storage.ErrExists. Any other error leaves that open: ask again.
// That is all it says once the target deleted the cell too, so end a hand-over
// on its source before the target's workspace goes on to another cell.
func (s *Store) AbortHandover(ctx context.Context, h Handover) error {
	_, err := s.api.AbortCellHandover(ctx, &cladefsdv1.AbortCellHandoverRequest{Plan: h.plan()})
	return mapErr("abort "+h.String(), err)
}
