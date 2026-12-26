package kept

import (
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// tick is how often pass looks whether who reads stdout left, where that does
// not end its wait for more to pass on (macOS).
const tick = 250 * time.Millisecond

// pass copies from to stdout and to rec until it ends, or who reads stdout
// leaves. Whichever end closes, the other is let go of too, so who is there
// learns so as it would have without hotbed-keep between them. errs says that
// what from carries is stderr as well.
func pass(from *os.File, rec *recorder, errs bool) {
	defer func() {
		letGo(os.Stdout)
		if errs {
			letGo(os.Stderr)
		}
	}()
	defer from.Close()
	read := piped(os.Stdout)
	buf := make([]byte, 64<<10)
	for {
		if read && !waitFor(from, os.Stdout) {
			break
		}
		n, err := from.Read(buf)
		if n > 0 {
			// Kept first: what comes after the pipe may stop everything. That
			// the worker did not take it, finish says.
			_, _ = rec.Write(buf[:n])
			if _, werr := os.Stdout.Write(buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			return
		}
	}
	rec.left.Store(true)
	rest, whole := cutOff(from)
	if len(rest) > 0 {
		_, _ = rec.Write(rest)
	}
	if !whole {
		rec.cut = "what read it left before it ended, so its last words may be missing"
	}
}

// waitFor waits until there is something to read from from, its end included,
// and says so, or that who reads to, a pipe, left first.
func waitFor(from, to *os.File) bool {
	fds := []unix.PollFd{{Fd: int32(from.Fd()), Events: unix.POLLIN}, {Fd: int32(to.Fd())}}
	for {
		if _, err := unix.Poll(fds, int(tick.Milliseconds())); err != nil && err != unix.EINTR {
			return true // for reading it to say
		}
		if fds[0].Revents != 0 {
			return true
		}
		if unread(to) {
			return false
		}
	}
}

// unread says whether who read the pipe to left.
func unread(to *os.File) bool {
	fds := []unix.PollFd{{Fd: int32(to.Fd()), Events: unix.POLLOUT}}
	_, err := unix.Poll(fds, 0)
	return err == nil && fds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0
}

// readLast reads what is in the pipe from, and closes it. That lets a writer
// the full pipe held up write more, so it reads on until nothing comes for a
// moment; one that never pauses is cut off all the same. Only when it came to
// the end is that whole: what may be written just before the close is lost.
func readLast(from *os.File) (rest []byte, whole bool) {
	defer from.Close()
	if !piped(from) {
		return nil, true
	}
	buf := make([]byte, 1<<20) // the most a pipe holds
	for len(rest) < buffered {
		fds := []unix.PollFd{{Fd: int32(from.Fd()), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 1)
		if err == nil && n == 0 {
			break
		}
		if err == nil {
			n, err = unix.Read(int(from.Fd()), buf)
		}
		switch {
		case err == unix.EINTR || err == unix.EAGAIN:
		case err != nil || n <= 0:
			return rest, err == nil // its end
		default:
			rest = append(rest, buf[:n]...)
		}
	}
	return rest, false
}

// piped says whether f is a pipe, or the socket some programs use for one.
func piped(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&(fs.ModeNamedPipe|fs.ModeSocket) != 0
}

// letGo closes f, one of hotbed-keep's own, if it is a pipe: who is at its
// other end may be waiting for that, with the command still to run on, or
// some of its output still to be sent.
func letGo(f *os.File) {
	if !piped(f) {
		return
	}
	// Not left closed: whatever is opened next would be f.
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer null.Close()
	_ = unix.Dup2(int(null.Fd()), int(f.Fd()))
}
