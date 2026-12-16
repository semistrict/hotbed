package unit

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHelperProcessState(t *testing.T) {
	if state, done := HelperProcessState(os.Getpid()); done || !strings.HasPrefix(state, "stat=") {
		t.Fatalf("live process: %q done=%t", state, done)
	}
	// Keep the process unreaped so its PID cannot be recycled during the check.
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	if err := waitExited(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if state, done := HelperProcessState(cmd.Process.Pid); !done || !strings.HasPrefix(state, "stat=Z ") {
		t.Fatalf("unreaped process: %q done=%t", state, done)
	}
	// Linux PIDs cannot exceed the signed 32-bit range.
	if state, done := HelperProcessState(1<<31 - 1); !done || state != "absent" {
		t.Fatalf("absent process: %q done=%t", state, done)
	}
}
