//go:build !linux

package guestd

// On macOS/BSD, unread PTY output remains in the slave's output queue
// (queried via TIOCOUTQ on the slave FD) until the master reads it.
const masterUnreadIoctl = 0
