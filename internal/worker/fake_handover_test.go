package worker

import (
	"context"
	"sync"
	"syscall"

	"google.golang.org/grpc"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
)

// fakeHandovers answers hand-overs as the cladefsds of both hosts would, by
// what cladefs's docs/operating.md says of each answer: a cell has one offer
// at a time, and a plan is good for one move.
type fakeHandovers struct {
	cladefsdv1.CladefsdClient
	handoverMu sync.Mutex
	offered    map[uint64]string // cell -> the secret of the plan it is offered by
	moved      map[string]bool   // secrets of the plans whose target took the cell
	spent      map[string]bool   // secrets of the plans aborted
	finished   []uint64
	preCopied  []uint64
	// receiveHook, when set, runs before (taken false) and after (taken true)
	// a cell is taken; an error it returns is the call's.
	receiveHook func(cell uint64, taken bool) error
}

func planOf(p *cladefsdv1.CellHandover) (cell uint64, secret string) {
	return p.GetCells()[0].GetCell(), string(p.GetSecret())
}

func (f *fakeHandovers) AllowCellPreCopy(context.Context, *cladefsdv1.AllowCellPreCopyRequest, ...grpc.CallOption) (*cladefsdv1.AllowCellPreCopyResponse, error) {
	return &cladefsdv1.AllowCellPreCopyResponse{}, nil
}

func (f *fakeHandovers) PreCopyCellHandover(_ context.Context, req *cladefsdv1.PreCopyCellHandoverRequest, _ ...grpc.CallOption) (*cladefsdv1.PreCopyCellHandoverResponse, error) {
	f.handoverMu.Lock()
	defer f.handoverMu.Unlock()
	cell, _ := planOf(req.GetPlan())
	f.preCopied = append(f.preCopied, cell)
	return &cladefsdv1.PreCopyCellHandoverResponse{TransferredBytes: 1 << 20}, nil
}

func (f *fakeHandovers) StartCellHandover(_ context.Context, req *cladefsdv1.StartCellHandoverRequest, _ ...grpc.CallOption) (*cladefsdv1.StartCellHandoverResponse, error) {
	f.handoverMu.Lock()
	defer f.handoverMu.Unlock()
	cell, secret := planOf(req.GetPlan())
	if by, ok := f.offered[cell]; ok && by != secret {
		return nil, syscall.EBUSY
	}
	if f.moved[secret] || f.spent[secret] {
		return nil, syscall.ESTALE
	}
	if f.offered == nil {
		f.offered = map[uint64]string{}
	}
	f.offered[cell] = secret
	return &cladefsdv1.StartCellHandoverResponse{Digests: [][]byte{[]byte("digest")}, Offers: []*cladefsdv1.CellOffer{{Copy: 1}}}, nil
}

func (f *fakeHandovers) ReceiveCellHandover(_ context.Context, req *cladefsdv1.ReceiveCellHandoverRequest, _ ...grpc.CallOption) (*cladefsdv1.ReceiveCellHandoverResponse, error) {
	cell, secret := planOf(req.GetPlan())
	f.handoverMu.Lock()
	hook := f.receiveHook
	f.handoverMu.Unlock()
	if hook != nil {
		if err := hook(cell, false); err != nil {
			return nil, err
		}
	}
	f.handoverMu.Lock()
	switch {
	case f.moved[secret]:
	case f.offered[cell] != secret || string(req.GetDigests()[0]) != "digest":
		f.handoverMu.Unlock()
		return nil, syscall.ESTALE
	default:
		delete(f.offered, cell)
		if f.moved == nil {
			f.moved = map[string]bool{}
		}
		f.moved[secret] = true
	}
	f.handoverMu.Unlock()
	if hook != nil {
		if err := hook(cell, true); err != nil {
			return nil, err
		}
	}
	return &cladefsdv1.ReceiveCellHandoverResponse{}, nil
}

func (f *fakeHandovers) FinishCellHandover(_ context.Context, req *cladefsdv1.FinishCellHandoverRequest, _ ...grpc.CallOption) (*cladefsdv1.FinishCellHandoverResponse, error) {
	f.handoverMu.Lock()
	defer f.handoverMu.Unlock()
	cell, secret := planOf(req.GetPlan())
	switch {
	case f.moved[secret]:
		f.finished = append(f.finished, cell)
		return &cladefsdv1.FinishCellHandoverResponse{}, nil
	case f.offered[cell] == secret:
		return nil, syscall.EBUSY
	}
	return nil, syscall.ESTALE
}

func (f *fakeHandovers) AbortCellHandover(_ context.Context, req *cladefsdv1.AbortCellHandoverRequest, _ ...grpc.CallOption) (*cladefsdv1.AbortCellHandoverResponse, error) {
	f.handoverMu.Lock()
	defer f.handoverMu.Unlock()
	cell, secret := planOf(req.GetPlan())
	if f.moved[secret] {
		return nil, syscall.EEXIST
	}
	if f.offered[cell] == secret {
		delete(f.offered, cell)
	}
	if f.spent == nil {
		f.spent = map[string]bool{}
	}
	f.spent[secret] = true
	return &cladefsdv1.AbortCellHandoverResponse{}, nil
}
