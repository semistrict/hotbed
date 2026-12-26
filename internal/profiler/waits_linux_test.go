//go:build linux && (amd64 || arm64)

package profiler

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/collector/receiver/xreceiver"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestSampledWait(t *testing.T) {
	long := sampledWait(uint64(3*time.Second)<<1 | 1)
	if long.took() != 3*time.Second || !long.forCPU() || long.stands() != 3*time.Second {
		t.Errorf("3 s for a CPU = %v, %v, stands for %v", long.took(), long.forCPU(), long.stands())
	}
	short := sampledWait(uint64(time.Millisecond) << 1)
	if short.took() != time.Millisecond || short.forCPU() || short.stands() != waitPeriod {
		t.Errorf("1 ms = %v, %v, stands for %v; want %v", short.took(), short.forCPU(), short.stands(), waitPeriod)
	}
}

// A kernel on which waits cannot be sampled leaves CPUs sampled, and says so of
// the waits alone.
func TestCPUsAreSampledWithoutWaits(t *testing.T) {
	p := NewOTel(DefaultSampleHz, "")
	p.startReceiverFn = func(context.Context) (xreceiver.Profiles, error) {
		p.setWaitErr(errors.New("no finish_task_switch"))
		return &fakeOTelReceiver{}, nil
	}
	if err := p.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if st := p.Status(); !st.Active || st.Error != "" {
		t.Errorf("CPUs: active=%v error=%q", st.Active, st.Error)
	}
	if got := p.QueryNode("n", &pb.GetProfileRequest{Kind: wait}); got.Active || !strings.Contains(got.StatusNote, "no finish_task_switch") {
		t.Errorf("waits: active=%v note=%q", got.Active, got.StatusNote)
	}
	if got := NewOTel(DefaultSampleHz, "not here").QueryNode("n", &pb.GetProfileRequest{Kind: wait}); got.Active || got.StatusNote != "not here" {
		t.Errorf("waits not to be sampled: active=%v note=%q", got.Active, got.StatusNote)
	}
}

//go:noinline
func napFirst(d time.Duration) time.Duration { return nap(d) }

//go:noinline
func napShort(d time.Duration) time.Duration { return nap(d) }

//go:noinline
func napLong(d time.Duration) time.Duration { return nap(d) }

func nap(d time.Duration) time.Duration {
	start := time.Now()
	ts := syscall.NsecToTimespec(int64(d))
	_ = syscall.Nanosleep(&ts, nil)
	return time.Since(start)
}

// The probe as the kernel runs it: what it samples adds up to the time threads
// waited, whether in one wait or in thousands of which it takes a few.
func TestKernelSamplesWaits(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("loading eBPF programs needs root")
	}
	p := NewOTel(DefaultSampleHz, "")
	if err := p.Start(t.Context()); err != nil {
		t.Skipf("this machine loads no eBPF profiler: %v", err)
	}
	defer p.Stop()
	if st := p.StatusOf(wait); !st.Active {
		t.Fatalf("waits are not sampled: %s", st.Error)
	}

	sampled := func(fn string) *pb.CommandProfile {
		return p.QueryNode("n", &pb.GetProfileRequest{Kind: wait, Query: fn})
	}
	// The profiler drops what a process does until it has looked the process up,
	// which it does one by one: at its start, all there are.
	for deadline := time.Now().Add(time.Minute); sampled("napFirst").MatchedSamples == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("no wait of this process was sampled in a minute; all that were:\n%s", strings.Join(folded(sampled("")), "\n"))
		}
		napFirst(2 * waitPeriod)
	}

	var short, long atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			runtime.LockOSThread()
			for range 100 {
				short.Add(int64(napShort(20 * time.Millisecond)))
			}
		})
	}
	wg.Go(func() {
		runtime.LockOSThread()
		long.Add(int64(napLong(1500 * time.Millisecond)))
	})
	wg.Wait()

	for _, tc := range []struct {
		fn     string
		waited time.Duration
		off    float64
	}{
		// A thousand samples or more: a fifth off is over six standard deviations.
		{"napShort", time.Duration(short.Load()), 0.2},
		{"napLong", time.Duration(long.Load()), 0.1},
	} {
		want := float64(tc.waited.Milliseconds())
		var got *pb.CommandProfile
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			got = sampled(tc.fn)
			if float64(got.MatchedSamples) >= want*(1-tc.off) || time.Now().After(deadline) {
				break
			}
		}
		if ms := float64(got.MatchedSamples); ms < want*(1-tc.off) || ms > want*(1+tc.off) {
			all := folded(sampled(""))
			t.Errorf("%s waited %v ms, sampled as %v (stacks %q); all that was sampled:\n%s", tc.fn, want, ms, folded(got), strings.Join(all[:min(len(all), 25)], "\n"))
		}
		for _, st := range folded(got) {
			if strings.Contains(st, "schedule") || strings.Contains(st, "finish_task_switch") {
				t.Errorf("a wait of %s ends in the scheduler: %s", tc.fn, st)
			}
		}
	}
}
