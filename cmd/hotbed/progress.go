package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/semistrict/hotbed/internal/api"
)

// progressSeen prints any Hotbed-Progress response header (a cockpit path
// such as "/commands/f-cladefs-g5-9c34da" or a full URL) to stderr once per
// resolved URL, so any RPC that may wait can give callers a live progress
// link without command-specific wiring.
type progressSeen struct {
	base    http.RoundTripper
	cockpit cockpit
	stderr  io.Writer
	mu      *sync.Mutex
	seen    map[string]bool
}

func (p progressSeen) Unwrap() http.RoundTripper { return p.base }

func (p progressSeen) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := p.base.RoundTrip(r)
	if err == nil && resp != nil {
		if raw := strings.TrimSpace(resp.Header.Get(api.ProgressHeader)); raw != "" {
			if target := resolveProgressURL(p.cockpit, raw); target != "" {
				p.mu.Lock()
				already := p.seen[target]
				p.seen[target] = true
				p.mu.Unlock()
				if !already {
					fmt.Fprintf(p.stderr, "hotbed: watch progress at %s\n", target)
				}
			}
		}
	}
	return resp, err
}

func resolveProgressURL(c cockpit, raw string) string {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if c.base == "" {
		return ""
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	return c.base + raw
}

// watchProgress wraps d.http and d.stream to surface Hotbed-Progress headers
// from both controller and worker RPC responses on d.stderr.
func watchProgress(d deps) deps {
	if d.stderr == nil {
		return d
	}
	mu := &sync.Mutex{}
	seen := map[string]bool{}
	wrap := func(c *http.Client) *http.Client {
		if c == nil {
			return nil
		}
		base := c.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		w := *c
		w.Transport = progressSeen{
			base:    base,
			cockpit: d.cockpit,
			stderr:  d.stderr,
			mu:      mu,
			seen:    seen,
		}
		return &w
	}
	d.http, d.stream = wrap(d.http), wrap(d.stream)
	return d
}

// Before RunCommand returns there may be no command in ps. Start the clock
// before the first lookup, including the first placement RPC and local Git
// work. Serialize notices with the existing RPC, queue and sync messages.
type runStartup struct {
	mu            sync.Mutex
	out           io.Writer
	started, last time.Time
	phase         string
	timer         *time.Timer
}

func (p *runStartup) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started = time.Now()
	p.last = p.started
	p.phase = "validating the command"
	p.timer = time.AfterFunc(5*time.Second, p.report)
}

func (p *runStartup) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
	return p.out.Write(b)
}

func (p *runStartup) report() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer == nil {
		return
	}
	// Existing progress (including transfer byte counts) takes precedence.
	if p.phase != "" && time.Since(p.last) >= 5*time.Second {
		fmt.Fprintf(p.out, "hotbed: starting run (%s elapsed): %s...\n", time.Since(p.started).Round(time.Second), p.phase)
	}
	p.timer.Reset(30 * time.Second)
}

func (p *runStartup) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

// Also used by sync and workspace helpers shared with other CLI commands.
func startupPhase(out io.Writer, format string, args ...any) {
	if p, ok := out.(*runStartup); ok {
		p.mu.Lock()
		p.phase = fmt.Sprintf(format, args...)
		p.mu.Unlock()
	}
}
