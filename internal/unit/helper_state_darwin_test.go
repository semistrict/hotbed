package unit

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestHelperProcessState(t *testing.T) {
	if state, done := HelperProcessState(os.Getpid()); done || !strings.HasPrefix(state, "stat=") {
		t.Fatalf("live process: %q, done=%t", state, done)
	}
	var p unix.KinfoProc
	p.Proc.P_flag = pWExit
	if got := exitingState(p); got != "exiting" {
		t.Fatalf("P_WEXIT: %q", got)
	}
	p.Proc.P_stat = sZomb
	if got := exitingState(p); got != "zombie" {
		t.Fatalf("SZOMB: %q", got)
	}
}
