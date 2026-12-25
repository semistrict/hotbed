package worker

import (
	"io"
	"strings"
)

// maxShellInput is the most kept of what is piped into a shell.
const maxShellInput = 16 << 10

// shellInput is a shell's input, which keep is given the start of as it is
// read: for a shell opened with no command, the commands it runs.
type shellInput struct {
	src  io.Reader
	keep func(input string)

	kept []byte
	cut  bool
}

func (i *shellInput) Read(p []byte) (int, error) {
	n, err := i.src.Read(p)
	if n == 0 || i.cut {
		return n, err
	}
	room := maxShellInput - len(i.kept)
	i.kept = append(i.kept, p[:min(n, room)]...)
	i.cut = n > room
	text := validText(string(i.kept))
	if i.cut {
		text += "\n… (more piped in, not kept)"
	}
	i.keep(text)
	return n, err
}

// validText is s as a protobuf string can hold it.
func validText(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }
