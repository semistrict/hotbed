//go:build darwin

package macworker

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestLiveExternalMachinedLifecycle exercises macworker.Supervisor against a
// real signed macOS machined binary (--cladefs-socket) and a real gRPC Health
// server emulating CladeFS.app's symlinked ~/.cladefs/cladefsd.sock:
//  1. machined waits until CladeFS.app is SERVING, then serves machined.sock
//     and answers ListMachines.
//  2. Flipping CladeFS.app Health to NOT_SERVING causes machined and the worker
//     to stop cleanly and Supervisor to enter "waiting" (never "error").
//  3. Restarting CladeFS.app brings a fresh machined + worker back to "running".
func TestLiveExternalMachinedLifecycle(t *testing.T) {
	machinedBin := os.Getenv("HOTBED_LIVE_MACHINED")
	if machinedBin == "" {
		t.Skip("set HOTBED_LIVE_MACHINED to a signed macOS machined binary with --cladefs-socket")
	}

	base, err := os.MkdirTemp("/tmp", "hblive")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	p := NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")
	_, hotbed := makeFakeBinaries(t, base)
	joinWorker(t, p, "https://controller.example.test")
	writeFakeCladefsConfig(t, p.CladefsApp, "s3://cells/live")

	seen := make(states, 128)
	var sawError atomic.Bool
	sup := &Supervisor{
		Paths:               p,
		Exe:                 hotbed,
		Machined:            machinedBin,
		Poll:                50 * time.Millisecond,
		MachinedStop:        10 * time.Second,
		WorkerStop:          5 * time.Second,
		CladefsAppInstalled: func() bool { return true },
		OnState: func(st State) {
			if st.State == "error" {
				sawError.Store(true)
			}
			seen <- st
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// 1. CladeFS.app is not running yet -> Supervisor stays in "waiting".
	seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting before CladeFS.app starts")

	// 2. Start CladeFS.app -> real machined connects via --cladefs-socket and serves.
	app := startFakeCladefsApp(t, p.CladefsApp, "s3://cells/live")
	first := seen.await(t, running, "running on real machined --cladefs-socket")
	idle, err := defaultMachinedIdle(t.Context(), p.Socket)
	if err != nil || !idle {
		t.Fatalf("defaultMachinedIdle on real machined.sock = (%v, %v), want (true, nil)", idle, err)
	}

	// 3. CladeFS.app drains (NOT_SERVING) -> real machined + worker stop cleanly.
	app.setNotServing()
	seen.await(t, func(st State) bool { return st.State == "waiting" }, "waiting after CladeFS.app drains")
	if alive(first.MachinedPID) || alive(first.WorkerPID) {
		t.Fatalf("real machined (%d) or worker (%d) survived CladeFS.app drain", first.MachinedPID, first.WorkerPID)
	}
	app.stop()

	// 4. CladeFS.app restarts -> real machined + worker resume cleanly.
	app.start(t)
	second := seen.await(t, func(st State) bool {
		return running(st) && st.MachinedPID != first.MachinedPID
	}, "running after CladeFS.app restarts")
	idle, err = defaultMachinedIdle(t.Context(), p.Socket)
	if err != nil || !idle {
		t.Fatalf("defaultMachinedIdle after resume = (%v, %v), want (true, nil)", idle, err)
	}
	if sawError.Load() {
		t.Fatalf("Supervisor unexpectedly entered error state during clean CladeFS.app drain/resume (second=%+v)", second)
	}
}
