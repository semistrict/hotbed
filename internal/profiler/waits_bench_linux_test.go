//go:build linux && (amd64 || arm64)

package profiler

import (
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// BenchmarkSwitch is what a switch from one thread to another costs with the
// profiler off, sampling CPUs, and sampling waits as well: two threads on one
// CPU pass a byte back and forth, which is nothing but switches. It needs root.
func BenchmarkSwitch(b *testing.B) {
	if os.Geteuid() != 0 {
		b.Skip("loading eBPF programs needs root")
	}
	for _, bc := range []struct {
		name string
		prof *OTelProfiler
	}{
		{"unprofiled", nil},
		{"cpu", NewOTel(DefaultSampleHz, "not in this benchmark")},
		{"cpu+waits", NewOTel(DefaultSampleHz, "")},
	} {
		b.Run(bc.name, func(b *testing.B) {
			if p := bc.prof; p != nil {
				if err := p.Start(b.Context()); err != nil {
					b.Fatal(err)
				}
				defer p.Stop()
				if st := p.StatusOf(pb.ProfileKind_PROFILE_KIND_WAIT); p.noWaits == "" && !st.Active {
					b.Fatal(st.Error)
				}
				// It first looks up every process there is.
				time.Sleep(2 * time.Second)
			}
			there, back := pipe(b), pipe(b)
			go func() {
				onCPU1()
				var x [1]byte
				for {
					if n, _ := unix.Read(there[0], x[:]); n != 1 {
						return
					}
					_, _ = unix.Write(back[1], x[:])
				}
			}()
			onCPU1()
			var x [1]byte
			for b.Loop() {
				_, _ = unix.Write(there[1], x[:])
				_, _ = unix.Read(back[0], x[:])
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/2, "ns/switch")
			_ = unix.Close(there[1])
		})
	}
}

// onCPU1 keeps the calling goroutine on a thread of its own on CPU 1, for good.
func onCPU1() {
	runtime.LockOSThread()
	var set unix.CPUSet
	set.Set(1)
	_ = unix.SchedSetaffinity(0, &set)
}

func pipe(b *testing.B) [2]int {
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		b.Fatal(err)
	}
	return fds
}
