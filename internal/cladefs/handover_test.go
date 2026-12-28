package cladefs

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestHandoverPrintsWithoutItsSecret(t *testing.T) {
	h, err := NewHandover(CellRef{Tenant: 1, Cell: 2}, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Secret) != 32 || bytes.Equal(h.Secret, make([]byte, 32)) {
		t.Fatalf("the secret is %d bytes, or zeros", len(h.Secret))
	}
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("moving", "plan", h)
	slog.New(slog.NewTextHandler(&logged, nil)).Info("moving", "plan", h)
	fmt.Fprintf(&logged, "%v %+v %#v %s %v", h, h, h, h, &h)
	for _, secret := range []string{string(h.Secret), hex.EncodeToString(h.Secret), fmt.Sprint(h.Secret), "Secret"} {
		if strings.Contains(logged.String(), secret) {
			t.Fatalf("a hand-over prints its secret: %s", logged.String())
		}
	}
	if again, _ := NewHandover(CellRef{Tenant: 1, Cell: 2}, 3, 4); bytes.Equal(again.Secret, h.Secret) {
		t.Fatal("two plans have one secret")
	}
}

func TestNewHandoverWantsTwoHosts(t *testing.T) {
	for _, hosts := range [][2]uint64{{0, 4}, {3, 0}, {3, 3}} {
		if h, err := NewHandover(CellRef{Cell: 2}, hosts[0], hosts[1]); err == nil {
			t.Errorf("planned a %v", h)
		}
	}
}

func TestNewBucketHandoverWantsAHigherPlacement(t *testing.T) {
	cell := CellRef{Tenant: 1, Cell: 2}
	h, err := NewBucketHandover(cell, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.plan().GetCells()[0]; got.GetSourceToken() != 3 || got.GetTargetToken() != 4 || got.GetSourceIncarnation() != 0 || got.GetTargetIncarnation() != 0 {
		t.Errorf("the plan names %v, want the placements 3 and 4 and no hosts", got)
	}
	for _, tokens := range [][2]uint64{{4, 4}, {4, 3}, {4, 0}, {0, 0}} {
		if h, err := NewBucketHandover(cell, tokens[0], tokens[1]); err == nil {
			t.Errorf("planned a %v", h)
		}
	}
}

func TestHandoverValidateRefusesWhatIsNoPlan(t *testing.T) {
	good, err := NewHandover(CellRef{Tenant: 1, Cell: 2}, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(*Handover){
		"no cell":                func(h *Handover) { h.Cell = 0 },
		"no secret":              func(h *Handover) { h.Secret = nil },
		"a short secret":         func(h *Handover) { h.Secret = h.Secret[:31] },
		"both hosts and tokens":  func(h *Handover) { h.SourceToken, h.TargetToken = 5, 6 },
		"neither host nor token": func(h *Handover) { h.Source, h.Target = 0, 0 },
	} {
		h := good
		spoil(&h)
		if err := h.Validate(); err == nil {
			t.Errorf("%s: took it for a plan: %v", name, h)
		}
	}
}
