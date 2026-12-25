package unit

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"testing"
)

// A command that has exited is over, whoever still holds its input open: a
// shell's client may never close it.
func TestStartWithStdinEndsWithTheCommand(t *testing.T) {
	t.Parallel()
	open, hold := io.Pipe()
	defer hold.Close()
	cmd := exec.Command("sh", "-c", "read line; echo got $line; exit 3")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := StartWithStdin(cmd, open); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(hold, "a line\n"); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait() // would not return, with cmd.Stdin the pipe
	if got := cmd.ProcessState.ExitCode(); got != 3 || out.String() != "got a line\n" {
		t.Errorf("exit %d, output %q; want 3 and what it read", got, out.String())
	}
}

// Its input ends when the reader does.
func TestStartWithStdinPassesOnItsEnd(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("cat")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := StartWithStdin(cmd, strings.NewReader("all of it")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil || out.String() != "all of it" {
		t.Errorf("cat = %q (%v), want all of it", out.String(), err)
	}
}
