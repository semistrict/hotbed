package unit

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// waitExited returns once child pid has exited, leaving it unreaped: a
// kqueue's NOTE_EXIT fires at exit, before any wait reaps it, and its ID
// stays its own until then. One already exited is ESRCH to register.
func waitExited(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)
	change := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	out := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, change, out, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ESRCH):
			return nil
		case err != nil:
			return err
		case n == 0:
			continue
		}
		if out[0].Flags&unix.EV_ERROR != 0 {
			if e := unix.Errno(out[0].Data); e != unix.ESRCH {
				return e
			}
		}
		return nil
	}
}

// A kinfo_proc's p_stat for a zombie, and its p_flag bit for one exiting
// (<sys/proc.h>): kqueue's NOTE_EXIT fires while the process exits, before
// it is a zombie.
const (
	sZomb  = 5
	pWExit = 0x00002000
)

// groupMembers lists the live (neither exiting nor zombie) processes in
// process group pgid.
func groupMembers(pgid int) ([]int, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	var live []int
	for _, p := range procs {
		if exitingState(p) == "" {
			live = append(live, int(p.Proc.P_pid))
		}
	}
	return live, nil
}

func exitingState(p unix.KinfoProc) string {
	if p.Proc.P_stat == sZomb {
		return "zombie"
	}
	if p.Proc.P_flag&pWExit != 0 {
		return "exiting"
	}
	return ""
}

// HelperProcessState reports the kernel snapshot and whether another signal
// would be redundant. A failed lookup is not evidence that the PID is gone.
func HelperProcessState(pid int) (string, bool) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return "unknown: " + err.Error(), false
	}
	if len(procs) == 0 {
		return "absent", true
	}
	p := procs[0]
	if state := exitingState(p); state != "" {
		return state, true
	}
	return fmt.Sprintf("stat=%d flags=%#x", p.Proc.P_stat, p.Proc.P_flag), false
}
