package daemonlog

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type capturedRecord struct {
	level slog.Level
	msg   string
	file  string
	attrs map[string]any
}

type captureHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	var file string
	if r.PC != 0 {
		frame, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		file = frame.File
	}
	h.mu.Lock()
	h.records = append(h.records, capturedRecord{level: r.Level, msg: r.Message, file: file, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestRepeatLimiterThrottlesIdenticalErrorsAndLogsRecovery(t *testing.T) {
	t.Parallel()
	h := &captureHandler{}
	now := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	l := &RepeatLimiter{
		Interval: 5 * time.Minute,
		Now:      func() time.Time { return now },
		Logger:   slog.New(h),
	}

	// Recovery when healthy is a no-op; nil error is a no-op.
	if l.Recover("recovered") {
		t.Fatal("Recover on healthy limiter should return false")
	}
	if l.Warn("ignored", nil) {
		t.Fatal("Warn(nil) should return false")
	}
	if len(h.records) != 0 {
		t.Fatalf("unexpected records before first error: %+v", h.records)
	}

	errDown := errors.New("dial unix /run/machined/machined.sock: no such file or directory")
	if !l.Warn("read incarnation", errDown, "slice", "hotbed.slice") {
		t.Fatal("first Warn should emit")
	}
	// Identical errors within the interval are suppressed.
	for range 3 {
		now = now.Add(5 * time.Second)
		if l.Warn("read incarnation", errDown, "slice", "hotbed.slice") {
			t.Fatal("identical Warn within interval should be suppressed")
		}
	}
	if len(h.records) != 1 {
		t.Fatalf("records after 3 suppressed repeats = %d, want 1", len(h.records))
	}

	// Periodic reminder fires once Interval elapses and reports suppressed count.
	now = now.Add(5 * time.Minute)
	if !l.Warn("read incarnation", errDown) {
		t.Fatal("reminder Warn after interval should emit")
	}
	if len(h.records) != 2 {
		t.Fatalf("records after reminder = %d, want 2", len(h.records))
	}
	if got := h.records[1].attrs["suppressed"]; got != int64(3) {
		t.Fatalf("reminder suppressed = %v (%T), want 3", got, got)
	}

	// A different error message logs immediately even within the interval.
	now = now.Add(10 * time.Second)
	if l.Warn("read incarnation", errDown) {
		t.Fatal("repeat right after reminder should be suppressed")
	}
	now = now.Add(5 * time.Second)
	errOther := errors.New("permission denied")
	if !l.Warn("read incarnation", errOther) {
		t.Fatal("distinct error should emit immediately")
	}
	if len(h.records) != 3 {
		t.Fatalf("records after distinct error = %d, want 3", len(h.records))
	}
	if got := h.records[2].attrs["suppressed"]; got != int64(1) {
		t.Fatalf("distinct error suppressed = %v (%T), want 1", got, got)
	}

	// Two more suppressed repeats, then recovery logs INFO with downFor & suppressed.
	now = now.Add(5 * time.Second)
	l.Warn("read incarnation", errOther)
	now = now.Add(5 * time.Second)
	l.Warn("read incarnation", errOther)
	now = now.Add(5 * time.Second)
	if !l.Recover("incarnation recovered", "incarnation", uint64(9)) {
		t.Fatal("Recover after failures should return true")
	}
	if len(h.records) != 4 {
		t.Fatalf("records after recovery = %d, want 4", len(h.records))
	}
	rec := h.records[3]
	if rec.level != slog.LevelInfo || rec.msg != "incarnation recovered" {
		t.Fatalf("recovery record = %+v, want INFO incarnation recovered", rec)
	}
	if got := rec.attrs["suppressed"]; got != int64(2) {
		t.Fatalf("recovery suppressed = %v, want 2", got)
	}
	if got := rec.attrs["downFor"]; got != 5*time.Minute+45*time.Second {
		t.Fatalf("recovery downFor = %v, want 5m45s", got)
	}

	// After recovery, the next error logs immediately again.
	now = now.Add(5 * time.Second)
	if !l.WarnAt(now, "read incarnation", errDown) {
		t.Fatal("first WarnAt after recovery should emit immediately")
	}
	if !l.RecoverAt(now.Add(time.Second), "incarnation recovered") {
		t.Fatal("RecoverAt should emit recovery")
	}

	// Every emitted record must attribute its source location to this caller,
	// not internal/daemonlog/repeat_limiter.go.
	for i, rec := range h.records {
		if !strings.HasSuffix(rec.file, "repeat_limiter_test.go") {
			t.Errorf("record[%d] (%s) source file = %q, want suffix repeat_limiter_test.go", i, rec.msg, rec.file)
		}
	}
}
