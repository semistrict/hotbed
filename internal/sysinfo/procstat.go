package sysinfo

import (
	"fmt"
	"strconv"
	"strings"
)

// ProcStat holds fields parsed from /proc/<pid>/stat.
type ProcStat struct {
	PID       int32
	Comm      string
	State     string
	PPID      int32
	Pgrp      int32 // process group
	MinFlt    int64
	MajFlt    int64
	UTime     int64 // clock ticks
	STime     int64 // clock ticks
	Threads   int32
	VSize     int64 // bytes
	RSS       int64 // pages
	Processor int32 // last CPU core executed on (-1 if unavailable)
}

// ParseProcStat parses a /proc/<pid>/stat line, handling spaces and parens in comm.
func ParseProcStat(line string) (ProcStat, error) {
	line = strings.TrimSpace(line)
	open := strings.IndexByte(line, '(')
	closeIdx := strings.LastIndexByte(line, ')')
	if open < 0 || closeIdx <= open || closeIdx+2 >= len(line) {
		return ProcStat{}, fmt.Errorf("malformed proc stat line")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line[:open]))
	if err != nil {
		return ProcStat{}, err
	}
	comm := line[open+1 : closeIdx]
	fields := strings.Fields(line[closeIdx+2:])
	// fields[0] is field #3 (state), fields[1] is #4 (ppid), etc.
	if len(fields) < 22 {
		return ProcStat{}, fmt.Errorf("short proc stat: %d fields", len(fields))
	}
	ppid, _ := strconv.Atoi(fields[1])
	pgrp, _ := strconv.Atoi(fields[2])               // field #5
	minflt, _ := strconv.ParseInt(fields[7], 10, 64) // field #10
	majflt, _ := strconv.ParseInt(fields[9], 10, 64) // field #12
	utime, _ := strconv.ParseInt(fields[11], 10, 64) // field #14
	stime, _ := strconv.ParseInt(fields[12], 10, 64) // field #15
	threads, _ := strconv.Atoi(fields[17])           // field #20
	vsize, _ := strconv.ParseInt(fields[20], 10, 64) // field #23
	rss, _ := strconv.ParseInt(fields[21], 10, 64)   // field #24
	cpuCore := int32(-1)
	if len(fields) >= 37 {
		if c, err := strconv.Atoi(fields[36]); err == nil { // field #39
			cpuCore = int32(c)
		}
	}
	return ProcStat{
		PID:       int32(pid),
		Comm:      comm,
		State:     fields[0],
		PPID:      int32(ppid),
		Pgrp:      int32(pgrp),
		MinFlt:    minflt,
		MajFlt:    majflt,
		UTime:     utime,
		STime:     stime,
		Threads:   int32(threads),
		VSize:     vsize,
		RSS:       rss,
		Processor: cpuCore,
	}, nil
}
