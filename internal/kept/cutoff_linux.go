package kept

import (
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// cutOff closes from, as who reads it does once they have had enough: a write
// to it from then on fails, as it would have to the pipe it stands in. It
// returns what had been written and not yet read, and whether that is whole.
//
// It is read after the close, not before, or what is written between the two
// would be lost: a writer the full pipe held up writes on as soon as some of
// it is read. An end to write to, never used, keeps the pipe there meanwhile.
func cutOff(from *os.File) (rest []byte, whole bool) {
	if _, err := unix.FcntlInt(from.Fd(), unix.F_GETPIPE_SZ, 0); err != nil {
		return readLast(from) // not a pipe
	}
	w, err := reopen(from, os.O_WRONLY)
	if err != nil {
		return readLast(from)
	}
	defer w.Close()
	from.Close()
	for range 100 {
		// With no one to read it no more can come, and this is all there is.
		// Someone else still may: in cmd | { hotbed-keep | head -1; } the shell.
		closed := unread(w)
		n, err := unix.IoctlGetInt(int(w.Fd()), unix.TIOCINQ)
		if err != nil {
			return rest, false
		}
		if closed && n == 0 {
			return rest, true
		}
		// To be read, the pipe is opened again, and what is written until it
		// is closed is for the next round. A writer held up is to find it
		// closed first.
		time.Sleep(time.Millisecond)
		if n == 0 {
			continue
		}
		r, err := reopen(w, os.O_RDONLY)
		if err != nil {
			return rest, false
		}
		more := make([]byte, n)
		n, err = io.ReadFull(r, more)
		r.Close()
		rest = append(rest, more[:n]...)
		if err != nil {
			return rest, false
		}
	}
	return rest, false
}

// reopen opens an end of the pipe f is one of.
func reopen(f *os.File, end int) (*os.File, error) {
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), end|unix.O_NONBLOCK, 0)
}
