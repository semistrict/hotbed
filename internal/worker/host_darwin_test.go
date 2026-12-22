//go:build darwin

package worker

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
)

func TestDarwinSystemCPU(t *testing.T) {
	t.Parallel()
	var sys darwinSystem
	cpu, err := sys.CPU()
	if err != nil {
		t.Fatalf("darwinSystem.CPU() err = %v, want nil", err)
	}
	if cpu.Busy < 0 || cpu.Busy > 1 || math.IsNaN(cpu.Busy) {
		t.Fatalf("darwinSystem.CPU().Busy = %v, want in [0, 1]", cpu.Busy)
	}
	if _, err := sys.Pressure("cpu"); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("darwinSystem.Pressure(cpu) err = %v, want ErrUnsupported", err)
	}
	memP, err := sys.Pressure("memory")
	if err != nil {
		t.Fatalf("darwinSystem.Pressure(memory) err = %v, want nil", err)
	}
	if memP < 0 || memP > 100 || math.IsNaN(memP) {
		t.Fatalf("darwinSystem.Pressure(memory) = %v, want in [0, 100]", memP)
	}
}

func TestDarwinMemoryPressurePercent(t *testing.T) {
	t.Parallel()
	if got := darwinMemoryPressurePercent(1, 78, true); got != 0 {
		t.Fatalf("normal/78 = %v, want 0", got)
	}
	if got := darwinMemoryPressurePercent(1, 28, true); got != 7 {
		t.Fatalf("normal/28 = %v, want 7 (triggers proactive reclaim without holding)", got)
	}
	if got := darwinMemoryPressurePercent(1, 10, true); got != 10 {
		t.Fatalf("normal/10 = %v, want 10 (capped below memPressureResumeAt)", got)
	}
	if got := darwinMemoryPressurePercent(2, 20, true); got != 30 {
		t.Fatalf("warn = %v, want 30 (>= admitPressure)", got)
	}
	if got := darwinMemoryPressurePercent(4, 5, true); got != 80 {
		t.Fatalf("critical = %v, want 80", got)
	}
}

func TestParseDarwinLoadavg(t *testing.T) {
	t.Parallel()
	makeRaw := func(ld0 uint32, fscale int64) []byte {
		raw := make([]byte, 24)
		binary.LittleEndian.PutUint32(raw[0:4], ld0)
		binary.LittleEndian.PutUint64(raw[16:24], uint64(fscale))
		return raw
	}

	got, err := parseDarwinLoadavg(makeRaw(2048*4, 2048), 8)
	if err != nil || math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("parseDarwinLoadavg(4.0 / 8) = (%v, %v), want (0.5, nil)", got, err)
	}
	got, err = parseDarwinLoadavg(makeRaw(2048*24, 2048), 8)
	if err != nil || got != 1 {
		t.Fatalf("parseDarwinLoadavg(24.0 / 8) = (%v, %v), want (1, nil)", got, err)
	}
	got, err = parseDarwinLoadavg(makeRaw(0, 2048), 8)
	if err != nil || got != 0 {
		t.Fatalf("parseDarwinLoadavg(0 / 8) = (%v, %v), want (0, nil)", got, err)
	}
	if _, err := parseDarwinLoadavg(make([]byte, 16), 8); err == nil {
		t.Fatal("parseDarwinLoadavg(short) = nil, want error")
	}
	if _, err := parseDarwinLoadavg(makeRaw(1024, 0), 8); err == nil {
		t.Fatal("parseDarwinLoadavg(fscale=0) = nil, want error")
	}
}
