package cladefs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"syscall"
	"time"

	cladefsdv1 "github.com/semistrict/cladefs/go/cladefsd/v1"
)

// Handover is a plan to move one cell, with what it holds, from the host of
// one cladefsd to that of another, which copies it from there and not through
// the bucket. Both take part by the same plan, so keep it from before
// StartHandover until FinishHandover or AbortHandover has answered. A VM's
// cells move by a plan each.
//
// Whoever has the secret can take the cell: a Handover prints without it.
type Handover struct {
	Secret       []byte
	Tenant, Cell uint64
	// The hosts, of an ephemeral cell: the incarnations of their cladefsds
	// (Store.Incarnation). A host that lost its disk has another, and takes no
	// part in the plan.
	Source, Target uint64
	// The placements, of a cell kept in the bucket: the source's fencing token
	// and the target's, a higher one.
	SourceToken, TargetToken uint64
}

// ErrOfferEnded is a cell that its source took back, or that moved otherwise,
// since it was offered.
var ErrOfferEnded = errors.New("the offer of the cell has ended")

// Offer is a cell as its source closed it, for one move of it.
type Offer struct {
	Digest      []byte
	Copy, Swaps uint64
}

// NewHandover plans to move an ephemeral cell from the cladefsd of incarnation
// source to the one of target. An aborted plan is spent: make a new one to try
// again.
func NewHandover(cell CellRef, source, target uint64) (Handover, error) {
	return Handover{Tenant: cell.Tenant, Cell: cell.Cell, Source: source, Target: target}.sealed()
}

// NewBucketHandover is NewHandover for a cell kept in the bucket.
func NewBucketHandover(cell CellRef, sourceToken, targetToken uint64) (Handover, error) {
	return Handover{Tenant: cell.Tenant, Cell: cell.Cell, SourceToken: sourceToken, TargetToken: targetToken}.sealed()
}

func (h Handover) sealed() (Handover, error) {
	h.Secret = make([]byte, 32)
	_, _ = rand.Read(h.Secret) // never fails
	return h, h.Validate()
}

// Validate says what makes h no plan.
func (h Handover) Validate() error {
	hosts := h.Source != 0 && h.Target != 0 && h.Source != h.Target && h.SourceToken == 0 && h.TargetToken == 0
	tokens := h.Source == 0 && h.Target == 0 && h.TargetToken > h.SourceToken
	if h.Cell == 0 || len(h.Secret) != 32 || hosts == tokens {
		return errors.New("cladefs: not a plan: " + h.String())
	}
	return nil
}

func (h Handover) String() string {
	if h.TargetToken != 0 {
		return fmt.Sprintf("hand-over of cell %s from placement %d to %d", FormatCellID(h.Tenant, h.Cell), h.SourceToken, h.TargetToken)
	}
	return fmt.Sprintf("hand-over of cell %s from host %d to host %d", FormatCellID(h.Tenant, h.Cell), h.Source, h.Target)
}

func (h Handover) GoString() string     { return h.String() }
func (h Handover) LogValue() slog.Value { return slog.StringValue(h.String()) }

func (h Handover) plan() *cladefsdv1.CellHandover {
	return &cladefsdv1.CellHandover{
		Secret: h.Secret,
		Tenant: h.Tenant,
		Cells: []*cladefsdv1.HandoverCell{{
			Cell: h.Cell, SourceIncarnation: h.Source, TargetIncarnation: h.Target, SourceToken: h.SourceToken, TargetToken: h.TargetToken,
		}},
	}
}

// AllowPreCopy lets h's target copy the cell ahead (PreCopyHandover), on the
// source, while the cell is in use.
func (s *Store) AllowPreCopy(ctx context.Context, h Handover) error {
	_, err := s.api.AllowCellPreCopy(ctx, &cladefsdv1.AllowCellPreCopyRequest{Plan: h.plan()})
	return mapErr("allow pre-copy for "+h.String(), err)
}

// PreCopyHandover copies ahead, on the target, what h's cell has, so that
// ReceiveHandover has little left to: in rounds, until one sends at most
// enough bytes.
func (s *Store) PreCopyHandover(ctx context.Context, h Handover, peer string, rounds uint32, enough uint64) (transferred uint64, err error) {
	resp, err := s.api.PreCopyCellHandover(ctx, &cladefsdv1.PreCopyCellHandoverRequest{Plan: h.plan(), Peer: peer, MaxRounds: rounds, StopBelowBytes: enough})
	if err != nil {
		return 0, mapErr("pre-copy for "+h.String(), err)
	}
	return resp.GetTransferredBytes(), nil
}

// StartHandover closes h's cell on the source and offers it to the target.
// Opening it on the source takes it back. storage.ErrBusy: it is open there
// still. Asked again after the offer ended, it makes a new one.
func (s *Store) StartHandover(ctx context.Context, h Handover) (Offer, error) {
	resp, err := s.api.StartCellHandover(ctx, &cladefsdv1.StartCellHandoverRequest{Plan: h.plan()})
	if err != nil {
		return Offer{}, mapErr("start "+h.String(), err)
	}
	if len(resp.GetDigests()) != 1 || len(resp.GetOffers()) != 1 {
		return Offer{}, fmt.Errorf("cladefs: start %s: %d digests and %d offers, want one of each", h, len(resp.GetDigests()), len(resp.GetOffers()))
	}
	return Offer{Digest: resp.GetDigests()[0], Copy: resp.GetOffers()[0].GetCopy(), Swaps: resp.GetOffers()[0].GetSwaps()}, nil
}

// ReceiveHandover copies h's cell from the source, whose cladefsd listens for
// others at peer, and takes it, on the target. It can be asked again. When it
// fails the cell may still have been taken: only AbortHandover tells. After
// ErrOfferEnded, asking again is of no use.
func (s *Store) ReceiveHandover(ctx context.Context, h Handover, peer string, o Offer) (transferred uint64, err error) {
	resp, err := s.api.ReceiveCellHandover(ctx, &cladefsdv1.ReceiveCellHandoverRequest{
		Plan: h.plan(), Peer: peer, Digests: [][]byte{o.Digest}, Offers: []*cladefsdv1.CellOffer{{Copy: o.Copy, Swaps: o.Swaps}},
	})
	if errors.Is(err, syscall.ESTALE) {
		return 0, fmt.Errorf("%w: %w", ErrOfferEnded, mapErr("receive "+h.String(), err))
	}
	if err != nil {
		return 0, mapErr("receive "+h.String(), err)
	}
	return resp.GetTransferredBytes(), nil
}

// FinishHandover ends h on its source once the target has the cell: it removes
// the source's old copy, if it has one still. It can be asked again, however
// late. storage.ErrBusy: the cell has yet to move.
func (s *Store) FinishHandover(ctx context.Context, h Handover) error {
	for delay := 25 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		_, err := s.api.FinishCellHandover(ctx, &cladefsdv1.FinishCellHandoverRequest{Plan: h.plan()})
		switch {
		case errors.Is(err, syscall.ESTALE): // no copy that h left is there
			return nil
		case errors.Is(err, syscall.EAGAIN): // the copy is in use for a moment
			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
			}
		}
		return mapErr("finish "+h.String(), err)
	}
}

// AbortHandover ends h on its source, when it failed or it is not known what
// became of it. The cell is the source's if it returns nil, no longer the
// source's if storage.ErrExists, and deleted if storage.ErrNotFound. Any other
// error leaves that open: ask again.
func (s *Store) AbortHandover(ctx context.Context, h Handover) error {
	_, err := s.api.AbortCellHandover(ctx, &cladefsdv1.AbortCellHandoverRequest{Plan: h.plan()})
	return mapErr("abort "+h.String(), err)
}
