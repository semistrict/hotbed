package kept

import (
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// cutOff closes from, as who reads it does once they have had enough: a write
// to it from then on fails, as it would have to the pipe it stands in. It
// returns what had been written and not yet read, and whether that is whole.
//
// Reading that would let a writer the full pipe holds up write more, to be
// lost as it is closed. So it is copied, and stays there until the close.
func cutOff(from *os.File) (rest []byte, whole bool) {
	fd := int(from.Fd())
	size, err := unix.FcntlInt(from.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		return readLast(from) // not a pipe
	}
	r, w, err := os.Pipe()
	if err != nil {
		return readLast(from)
	}
	defer r.Close()
	defer w.Close()
	_, _ = unix.FcntlInt(w.Fd(), unix.F_SETPIPE_SZ, size)
	// Once as much is there as a moment ago, its writer waits: for room, or
	// for more to say.
	there := -1
	for range 100 {
		was := there
		if there, err = unix.IoctlGetInt(fd, unix.TIOCINQ); err != nil {
			return readLast(from)
		}
		if there == was {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if there == 0 {
		return nil, from.Close() == nil
	}
	n, err := unix.Tee(fd, int(w.Fd()), size, unix.SPLICE_F_NONBLOCK)
	if there, ierr := unix.IoctlGetInt(fd, unix.TIOCINQ); err != nil || ierr != nil || int64(there) != n {
		return readLast(from) // not all of it fits
	}
	from.Close()
	w.Close()
	rest, err = io.ReadAll(r)
	return rest, err == nil
}
