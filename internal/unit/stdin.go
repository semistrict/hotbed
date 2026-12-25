package unit

import (
	"fmt"
	"io"
	"os/exec"
)

// StartWithStdin starts cmd with stdin (none, for nil) as its input, and lets
// cmd.Wait return once cmd has exited. With cmd.Stdin set, Wait goes on until
// stdin ends as well, and a shell's client may keep its side open for good.
func StartWithStdin(cmd *exec.Cmd, stdin io.Reader) error {
	if stdin == nil {
		return cmd.Start()
	}
	w, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("pipe its input: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		// Fails once cmd has exited: Wait closes w.
		_, _ = io.Copy(w, stdin)
		_ = w.Close()
	}()
	return nil
}
