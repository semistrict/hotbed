package guestd

import (
	"bytes"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/pty"
)

// Regression test for board #17278: under heavy CPU load, the master pump
// goroutine may not run its first Read for >250ms after the shell exits.
// Post-exit teardown (releaseTerminal + terminalDrainPatience wait before
// closing master) must not close master before the delayed pump drains the
// final output.
func TestReleaseTerminalWaitsForDelayedMasterDrain(t *testing.T) {
	master, slave, _, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer master.Close()

	const payload = "SHELL-DELAYED\n"
	if _, err := slave.Write([]byte(payload)); err != nil {
		_ = slave.Close()
		t.Fatalf("slave.Write: %v", err)
	}

	// Delay longer than shell.go's former 250ms post-exit master close timeout.
	const delay = 350 * time.Millisecond
	pumped := make(chan struct{})
	var got bytes.Buffer
	go func() {
		defer close(pumped)
		time.Sleep(delay)
		buf := make([]byte, 256)
		for {
			n, rerr := master.Read(buf)
			if n > 0 {
				got.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()

	_ = releaseTerminal(master, slave, pumped)
	select {
	case <-pumped:
	case <-time.After(terminalDrainPatience):
		_ = master.Close()
		<-pumped
		t.Fatal("pump did not drain and observe EOF/EIO within terminalDrainPatience")
	}
	if got.String() != "SHELL-DELAYED\r\n" {
		t.Fatalf("master read %q, want %q", got.String(), "SHELL-DELAYED\r\n")
	}
}
