//go:build linux

package guestd

import "golang.org/x/sys/unix"

// masterUnreadIoctl queries bytes buffered on the PTY master ready to read.
// On Linux, PTY writes move straight from slave to master (so slave TIOCOUTQ
// is immediately 0 while master TIOCINQ/FIONREAD holds the unread bytes).
const masterUnreadIoctl = unix.TIOCINQ
