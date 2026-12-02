//go:build linux

package guestd

import (
	"errors"
	"slices"
	"syscall"
	"testing"
)

func TestQuiesceRootFSRemountRO(t *testing.T) {
	var calls []string
	thaw := quiesceRootFSWithOps(quiesceOps{
		sync:      func() { calls = append(calls, "sync") },
		remountRO: func() error { calls = append(calls, "remountRO"); return nil },
		openRoot:  func() (int, error) { calls = append(calls, "openRoot"); return 9, nil },
		freeze:    func(int) error { calls = append(calls, "freeze"); return nil },
		thaw:      func(int) error { calls = append(calls, "thaw"); return nil },
		closeFD:   func(int) error { calls = append(calls, "close"); return nil },
	})
	if thaw != nil {
		t.Fatal("expected nil thaw callback when remountRO succeeds")
	}
	if !slices.Equal(calls, []string{"sync", "remountRO"}) {
		t.Fatalf("calls = %v, want [sync remountRO]", calls)
	}
}

func TestQuiesceRootFSFallsBackToFIFREEZE(t *testing.T) {
	var calls []string
	thaw := quiesceRootFSWithOps(quiesceOps{
		sync:      func() { calls = append(calls, "sync") },
		remountRO: func() error { calls = append(calls, "remountRO"); return syscall.EBUSY },
		openRoot:  func() (int, error) { calls = append(calls, "openRoot"); return 42, nil },
		freeze:    func(fd int) error { calls = append(calls, "freeze"); return nil },
		thaw:      func(fd int) error { calls = append(calls, "thaw"); return nil },
		closeFD:   func(fd int) error { calls = append(calls, "close"); return nil },
	})
	if thaw == nil {
		t.Fatal("expected non-nil thaw callback when FIFREEZE succeeds")
	}
	if !slices.Equal(calls, []string{"sync", "remountRO", "openRoot", "freeze"}) {
		t.Fatalf("calls before thaw = %v", calls)
	}
	thaw()
	if !slices.Equal(calls, []string{"sync", "remountRO", "openRoot", "freeze", "thaw", "close"}) {
		t.Fatalf("calls after thaw = %v", calls)
	}
}

func TestQuiesceRootFSClosesFDOnFreezeError(t *testing.T) {
	var calls []string
	thaw := quiesceRootFSWithOps(quiesceOps{
		sync:      func() { calls = append(calls, "sync") },
		remountRO: func() error { calls = append(calls, "remountRO"); return syscall.EBUSY },
		openRoot:  func() (int, error) { calls = append(calls, "openRoot"); return 42, nil },
		freeze:    func(fd int) error { calls = append(calls, "freeze"); return errors.New("not supported") },
		thaw:      func(fd int) error { calls = append(calls, "thaw"); return nil },
		closeFD:   func(fd int) error { calls = append(calls, "close"); return nil },
	})
	if thaw != nil {
		t.Fatal("expected nil thaw callback when FIFREEZE fails")
	}
	if !slices.Equal(calls, []string{"sync", "remountRO", "openRoot", "freeze", "close"}) {
		t.Fatalf("calls = %v, want [sync remountRO openRoot freeze close]", calls)
	}
}
