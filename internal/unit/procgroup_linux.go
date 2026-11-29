package unit

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/sysinfo"
)

// waitExited returns once child pid has exited, leaving it unreaped
// (WNOWAIT): its ID stays its own until it is reaped.
func waitExited(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// groupMembers lists the live (not zombie) processes in process group pgid.
func groupMembers(pgid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var live []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a process
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue // exited and reaped since the listing
		}
		if err != nil {
			return nil, err
		}
		st, err := sysinfo.ParseProcStat(string(stat))
		if err != nil {
			return nil, fmt.Errorf("/proc/%d/stat: %w", pid, err)
		}
		// Z is a zombie, X (x) one being reaped.
		if int(st.Pgrp) == pgid && st.State != "Z" && st.State != "X" && st.State != "x" {
			live = append(live, pid)
		}
	}
	return live, nil
}
