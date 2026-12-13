package guestd

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// terminalReadPatience bounds how long waitTerminalRead waits without
// draining progress for a terminal's output to be read.
const terminalReadPatience = 2 * time.Second

// terminalDrainPatience bounds how long post-exit cleanup waits for the
// master read pump to observe EIO/EOF after guestd closes its slave FD
// (in case a grandchild kept the slave open).
const terminalDrainPatience = 2 * time.Second

// releaseTerminal lets go of guestd's hold on a terminal (its slave end),
// kept while a command ran in it, once what the command wrote there has been
// read from its master (waitTerminalRead) by the pump that ends with pumped.
// Its hold is then the last but for what outlived the command, and closing
// a terminal's last hold discards what is unread on macOS (BSD's ttyclose
// flushes). Waiting on both slave TIOCOUTQ and master FIONREAD also ensures
// Linux's master input buffer has been drained by the pump before we proceed
// to post-exit master teardown under heavy scheduling load. It returns how
// many bytes went unread.
func releaseTerminal(master, slave *os.File, pumped <-chan struct{}) int {
	unread := waitTerminalRead(master, slave, pumped)
	_ = slave.Close()
	return unread
}

// terminalUnread returns the number of unread bytes still buffered in the
// terminal's slave output queue (TIOCOUTQ, macOS) and master input queue
// (FIONREAD, Linux & macOS).
func terminalUnread(master, slave *os.File) int {
	total := 0
	if slave != nil {
		if sc, err := slave.SyscallConn(); err == nil {
			var n int
			var ierr error
			if err := sc.Control(func(fd uintptr) { n, ierr = unix.IoctlGetInt(int(fd), unix.TIOCOUTQ) }); err == nil && ierr == nil && n > 0 {
				total += n
			}
		}
	}
	if master != nil && masterUnreadIoctl != 0 {
		if sc, err := master.SyscallConn(); err == nil {
			var n int
			var ierr error
			if err := sc.Control(func(fd uintptr) { n, ierr = unix.IoctlGetInt(int(fd), masterUnreadIoctl) }); err == nil && ierr == nil && n > 0 {
				total += n
			}
		}
	}
	return total
}

// waitTerminalRead waits until what was written to the terminal has been read
// from its master, the pump reading the master has ended (pumped), or
// terminalReadPatience has passed without draining progress. It returns how
// many bytes were still unread.
//
// The kernel tells how much is unread (TIOCOUTQ on the slave, FIONREAD on the
// master) but sends no event once it is all read, so this polls. Linux's ptys
// pass output straight to the master's side, where slave TIOCOUTQ is 0 at once
// while master FIONREAD holds the unread bytes; macOS keeps it in the slave's
// output queue until the master reads it.
func waitTerminalRead(master, slave *os.File, pumped <-chan struct{}) int {
	now := time.Now()
	idleDeadline := now.Add(terminalReadPatience)
	hardDeadline := now.Add(5 * terminalReadPatience)
	lastUnread := -1
	for pause := 100 * time.Microsecond; ; pause = min(2*pause, 10*time.Millisecond) {
		unread := terminalUnread(master, slave)
		if unread == 0 {
			return 0
		}
		now = time.Now()
		if lastUnread >= 0 && unread < lastUnread {
			idleDeadline = now.Add(terminalReadPatience)
		}
		lastUnread = unread
		if now.After(idleDeadline) || now.After(hardDeadline) {
			return unread
		}
		select {
		case <-pumped:
			return unread
		case <-time.After(pause):
		}
	}
}
