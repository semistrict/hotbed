package vm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestDrainProgressWaitsForBlockedGuest(t *testing.T) {
	dir := shortSockDir(t)
	host := filepath.Join(dir, "host")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: host, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	b, err := startProgressBridge(filepath.Join(dir, "vm"), host, "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	m := &Manager{instances: map[string]*Instance{"vm": {progress: b}}}
	guest, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: b.sockPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	deadline := time.Now().Add(10 * time.Second)
	ln.SetDeadline(deadline)
	guest.SetDeadline(deadline)
	server, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	server.SetDeadline(deadline)
	payload := bytes.Repeat([]byte("cache"), 1<<20)
	written := make(chan error, 1)
	go func() {
		_, err := server.Write(payload)
		server.Close()
		written <- err
	}()
	// Wait for a byte to prove the response is in flight, then stall the reader.
	first := make([]byte, 1)
	if _, err := io.ReadFull(guest, first); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.DrainProgress(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("drain returned %v with guest blocked", err)
	}
	rest, err := io.ReadAll(guest)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(first, rest...), payload) {
		t.Fatal("incomplete cache response")
	}
	// Keep the guest write half open. Only the response must finish.
	ctx, cancel = context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := m.DrainProgress(ctx); err != nil {
		t.Fatal(err)
	}
}
