package guestd

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// terminalReadPatience bounds how long waitTerminalRead waits for a
// terminal's output to be read.
const terminalReadPatience = 2 * time.Second

// releaseTerminal lets go of guestd's hold on a terminal (its slave end),
// kept while a command ran in it, once what the command wrote there has been
// read from its master (waitTerminalRead) by the pump that ends with pumped.
// Its hold is then the last but for what outlived the command, and closing
// a terminal's last hold discards what is unread on macOS (BSD's ttyclose
// flushes). It returns how many bytes went unread.
func releaseTerminal(slave *os.File, pumped <-chan struct{}) int {
	unread := waitTerminalRead(slave, pumped)
	_ = slave.Close()
	return unread
}

// waitTerminalRead waits until what was written to the terminal whose slave
// end is slave has been read from its master, the pump reading the master
// has ended (pumped), or terminalReadPatience has passed. It returns how
// many bytes were still unread.
//
// The kernel tells how much is unread (TIOCOUTQ on the slave) but sends no
// event once it is all read, so this polls. Linux's ptys pass output
// straight to the master's side, where it is 0 at once; macOS keeps it in
// the slave's output queue until the master reads it.
func waitTerminalRead(slave *os.File, pumped <-chan struct{}) int {
	sc, err := slave.SyscallConn()
	if err != nil {
		return 0
	}
	deadline := time.Now().Add(terminalReadPatience)
	for pause := 100 * time.Microsecond; ; pause = min(2*pause, 10*time.Millisecond) {
		var unread int
		var ierr error
		if err := sc.Control(func(fd uintptr) { unread, ierr = unix.IoctlGetInt(int(fd), unix.TIOCOUTQ) }); err != nil || ierr != nil {
			return 0
		}
		if unread == 0 || time.Now().After(deadline) {
			return unread
		}
		select {
		case <-pumped:
			return unread
		case <-time.After(pause):
		}
	}
}
