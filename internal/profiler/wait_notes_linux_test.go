//go:build linux && (amd64 || arm64)

package profiler

import (
	"encoding/binary"
	"testing"
	"unsafe"
)

func TestRawNoteIsLaidOutAsTheProbeWritesIt(t *testing.T) {
	var raw rawNote
	if got, want := binary.Size(raw), int(unsafe.Offsetof(raw.Stack))+8*noteFrames; got != want || unsafe.Offsetof(raw.Stack) != 56 || unsafe.Offsetof(raw.StackBytes) != 48 || unsafe.Offsetof(raw.Comm) != 32 {
		t.Errorf("a rawNote is %d bytes, want %d", got, want)
	}
}
