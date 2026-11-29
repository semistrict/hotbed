package sysinfo

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestParseProcStat(t *testing.T) {
	// Comm contains spaces and parentheses; parser must find the LAST ')'.
	// Field #25 is rsslim, #26..#37 are 12 zero fields, #38 is exit_signal (17), #39 is processor (5).
	line := "12345 (my (weird) proc) S 100 12345 100 0 -1 4194304 10 0 2 0 250 75 0 0 20 0 4 0 9999 104857600 4096 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 5"
	got, err := ParseProcStat(line)
	if err != nil {
		t.Fatalf("ParseProcStat: %v", err)
	}
	want := ProcStat{
		PID:       12345,
		Comm:      "my (weird) proc",
		State:     "S",
		PPID:      100,
		Pgrp:      12345,
		MinFlt:    10,
		MajFlt:    2,
		UTime:     250,
		STime:     75,
		Threads:   4,
		VSize:     104857600,
		RSS:       4096,
		Processor: 5,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("mismatch (-want +got):\n%s", diff)
	}
}
