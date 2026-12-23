package daemonlog

import (
	"log/slog"
	"sync"
	"time"
)

// DefaultRepeatInterval is how long RepeatLimiter suppresses identical
// consecutive warnings before emitting a periodic reminder with the suppressed
// count.
const DefaultRepeatInterval = 5 * time.Minute

// RepeatLimiter throttles repeated WARN logs from periodic background polls
// (such as 5s heartbeat checks against a restarting daemon) while preserving
// immediate visibility on the first failure, any change in error message, a
// periodic reminder with the suppressed count, and recovery.
//
// Its zero value is ready to use with DefaultRepeatInterval and slog.Default().
type RepeatLimiter struct {
	mu         sync.Mutex
	Interval   time.Duration    // reminder interval for repeated identical errors (default DefaultRepeatInterval)
	Now        func() time.Time // optional clock (default time.Now)
	Logger     *slog.Logger     // optional logger (default slog.Default())
	active     bool
	lastErr    string
	firstAt    time.Time
	lastLogged time.Time
	suppressed int
}

func (r *RepeatLimiter) nowTime() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *RepeatLimiter) interval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return DefaultRepeatInterval
}

func (r *RepeatLimiter) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// Warn records err at the current time and logs a WARN record if this is the
// first failure, the error text changed, or Interval has elapsed since the last
// warning. It returns true when a record was emitted.
func (r *RepeatLimiter) Warn(msg string, err error, attrs ...any) bool {
	return r.WarnAt(r.nowTime(), msg, err, attrs...)
}

// WarnAt is like Warn using an explicit timestamp now.
func (r *RepeatLimiter) WarnAt(now time.Time, msg string, err error, attrs ...any) bool {
	if err == nil {
		return false
	}
	errText := err.Error()
	r.mu.Lock()
	var (
		emit       bool
		suppressed int
	)
	switch {
	case !r.active:
		r.active = true
		r.lastErr = errText
		r.firstAt = now
		r.lastLogged = now
		r.suppressed = 0
		emit = true
	case errText != r.lastErr:
		suppressed = r.suppressed
		r.lastErr = errText
		r.lastLogged = now
		r.suppressed = 0
		emit = true
	case now.Sub(r.lastLogged) >= r.interval():
		suppressed = r.suppressed
		r.lastLogged = now
		r.suppressed = 0
		emit = true
	default:
		r.suppressed++
	}
	logger := r.logger()
	r.mu.Unlock()
	if !emit {
		return false
	}
	args := make([]any, 0, len(attrs)+4)
	args = append(args, attrs...)
	args = append(args, "err", err)
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	logger.Warn(msg, args...)
	return true
}

// Recover clears any active failure state at the current time and logs an INFO
// recovery record with downFor (and suppressed, if any warnings were skipped).
// It returns true when transitioning from failing to healthy.
func (r *RepeatLimiter) Recover(msg string, attrs ...any) bool {
	return r.RecoverAt(r.nowTime(), msg, attrs...)
}

// RecoverAt is like Recover using an explicit timestamp now.
func (r *RepeatLimiter) RecoverAt(now time.Time, msg string, attrs ...any) bool {
	r.mu.Lock()
	if !r.active {
		r.mu.Unlock()
		return false
	}
	suppressed := r.suppressed
	downFor := max(now.Sub(r.firstAt), 0)
	r.active = false
	r.lastErr = ""
	r.firstAt = time.Time{}
	r.lastLogged = time.Time{}
	r.suppressed = 0
	logger := r.logger()
	r.mu.Unlock()

	args := make([]any, 0, len(attrs)+4)
	args = append(args, attrs...)
	args = append(args, "downFor", downFor.Round(time.Millisecond))
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	logger.Info(msg, args...)
	return true
}
