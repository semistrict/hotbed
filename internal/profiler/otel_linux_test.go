//go:build linux && (amd64 || arm64)

package profiler

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/receiver/xreceiver"
)

type fakeOTelReceiver struct {
	shutdownCalls int
}

func (f *fakeOTelReceiver) Start(context.Context, component.Host) error { return nil }
func (f *fakeOTelReceiver) Shutdown(context.Context) error {
	f.shutdownCalls++
	return nil
}

func TestOTelProfilerStartRetriesTransientSystemAnalysisError(t *testing.T) {
	p := NewOTel(DefaultSampleHz, "")
	p.retryBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	var attempts int
	fake := &fakeOTelReceiver{}
	p.startReceiverFn = func(context.Context) (xreceiver.Profiles, error) {
		attempts++
		if attempts < 3 {
			return nil, errors.New("start opentelemetry ebpf profiler: failed to load eBPF tracer: system analysis helper failed at 0x20: numerical result out of range (helper err=-34)")
		}
		return fake, nil
	}

	if err := p.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v, want nil after retries", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	st := p.Status()
	if !st.Active || st.Error != "" {
		t.Fatalf("Status() = (%v, %q), want (true, \"\")", st.Active, st.Error)
	}
	p.Stop()
	if fake.shutdownCalls != 1 {
		t.Fatalf("shutdownCalls = %d, want 1", fake.shutdownCalls)
	}
}

func TestOTelProfilerStartDoesNotRetryPermanentError(t *testing.T) {
	p := NewOTel(DefaultSampleHz, "")
	p.retryBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	var attempts int
	permErr := errors.New("start opentelemetry ebpf profiler: operation not permitted")
	p.startReceiverFn = func(context.Context) (xreceiver.Profiles, error) {
		attempts++
		return nil, permErr
	}

	if err := p.Start(t.Context()); !errors.Is(err, permErr) {
		t.Fatalf("Start() error = %v, want %v", err, permErr)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry permanent errors)", attempts)
	}
	st := p.Status()
	if st.Active || st.Error != permErr.Error() {
		t.Fatalf("Status() = (%v, %q), want (false, %q)", st.Active, st.Error, permErr.Error())
	}
}

func TestOTelProfilerStartRespectsContextCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	p := NewOTel(DefaultSampleHz, "")
	p.retryBackoffs = []time.Duration{10 * time.Second}
	var attempts int
	p.startReceiverFn = func(context.Context) (xreceiver.Profiles, error) {
		attempts++
		cancel()
		return nil, errors.New("system analysis helper failed at 0x20: numerical result out of range (helper err=-34)")
	}

	if err := p.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start() error = %v, want context.Canceled", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}
