package kept

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// buffered is how much output waits for the worker before the command
	// waits too: nothing it wrote is given up for a worker that restarts.
	buffered = 4 << 20
	// linger is how long a line waits for more to go with it.
	linger = 50 * time.Millisecond
	// lineWait is how long output that ends in no newline waits for one: a
	// line sent in parts is one line to who reads the command's output, but
	// not in the log, where another command's may come in between.
	lineWait = time.Second
	// sayAfter is how long the worker takes nothing before hotbed-keep says
	// so.
	sayAfter = 15 * time.Second
	// unknownFor is how long a worker may not know the run: one that has
	// just started, or been handed the run's VM, learns of it first.
	unknownFor = time.Minute
	// giveUp is how long the worker may take none of the output before the
	// command goes on without: well past any restart or move of the run, and
	// what was lost is said in the run's record, where no filter drops it.
	giveUp = 5 * time.Minute
	// lastWord is how long hotbed-keep then tries to say so.
	lastWord = 30 * time.Second
)

// A recorder sends what one command writes to its run's kept log.
type recorder struct {
	base   string // the run's endpoint, with Path
	http   *http.Client
	say    func(format string, args ...any)
	giveUp time.Duration
	n      int32
	// left says that what read the output left before its end: set before the
	// command can learn of it. cut is why some of the output may be missing
	// then, though all of buf is sent, or empty.
	left atomic.Bool
	cut  string

	wake chan struct{} // signalled as more is written
	done chan struct{} // closed once no more comes
	idle chan struct{} // closed once all is sent, or given up

	mu     sync.Mutex
	taken  *sync.Cond // the worker took some of buf, or refused it
	buf    []byte     // written, not yet taken by the worker
	off    int64      // where buf starts in the command's output
	wrote  time.Time
	failed error
}

// errRefused is a worker's answer that no other try changes.
type errRefused struct{ why string }

func (e *errRefused) Error() string { return e.why }

// record starts keeping command in the kept log of the run whose endpoint is
// endpoint, waiting for its worker at most startWait, and from then on at
// most giveUp for it to take what the command writes.
func record(endpoint, command string, startWait, giveUp time.Duration, say func(string, ...any)) (*recorder, error) {
	r := &recorder{
		giveUp: giveUp,
		base:   strings.TrimSuffix(endpoint, "/") + Path,
		http:   &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConns: 1}},
		say:    say, wake: make(chan struct{}, 1), done: make(chan struct{}), idle: make(chan struct{}),
	}
	r.taken = sync.NewCond(&r.mu)
	answer, err := r.post("?id="+url.QueryEscape(rand.Text()), []byte(command), startWait)
	if err != nil {
		return nil, err
	}
	var s started
	if err := json.Unmarshal(answer, &s); err != nil || s.Number <= 0 {
		return nil, fmt.Errorf("the worker answered %q, not the kept command's number", answer)
	}
	r.n = s.Number
	go r.send()
	return r, nil
}

// Write takes p of the command's output, waiting while the worker is behind.
// It fails only once the worker refused the output for good, or was given up.
func (r *recorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.buf) >= buffered && r.failed == nil {
		r.taken.Wait()
	}
	if r.failed != nil {
		return 0, r.failed
	}
	r.buf = append(r.buf, p...)
	r.wrote = time.Now()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return len(p), nil
}

// finish waits until the worker has all of the output, or will not have it,
// then tells it how the command ended, and why the rest of the output is
// missing if it is. It returns why some of this was not kept.
func (r *recorder) finish(end End) error {
	close(r.done)
	<-r.idle
	how, patience := url.Values{}, r.giveUp
	if end.Code != nil {
		how.Set("exit", strconv.Itoa(int(*end.Code)))
	}
	if end.CutOff {
		how.Set("cutoff", "1")
	}
	if r.failed != nil {
		how.Set("lost", r.failed.Error())
		patience = min(patience, lastWord)
	} else if r.cut != "" {
		how.Set("lost", r.cut)
	}
	_, err := r.post(fmt.Sprintf("/%d/end?%s", r.n, how.Encode()), nil, patience)
	return cmp.Or(r.failed, err)
}

// send sends the output on until it is done.
func (r *recorder) send() {
	defer close(r.idle)
	for {
		done := r.finishing()
		r.mu.Lock()
		piece, wait := r.nextLocked(done, time.Now())
		off := r.off
		r.mu.Unlock()
		if piece == nil {
			if done {
				return
			}
			r.sleep(wait)
			continue
		}
		_, err := r.post(fmt.Sprintf("/%d?offset=%d", r.n, off), piece, r.giveUp)
		r.mu.Lock()
		if err != nil {
			r.failed, r.buf = err, nil
		} else {
			r.off += int64(len(piece))
			r.buf = append(r.buf[:0], r.buf[len(piece):]...)
		}
		r.taken.Broadcast()
		r.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (r *recorder) finishing() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// nextLocked is the output to send now, a copy: whole lines, unless it is
// done or its last line has waited long enough. With nothing to send yet it
// is nil, and how long until there may be (0 for until more is written).
// Call with r.mu held.
func (r *recorder) nextLocked(done bool, now time.Time) ([]byte, time.Duration) {
	if len(r.buf) == 0 {
		return nil, 0
	}
	n := min(len(r.buf), maxPiece)
	if whole := bytes.LastIndexByte(r.buf[:n], '\n') + 1; whole > 0 {
		n = whole
	} else if quiet := now.Sub(r.wrote); !done && n < maxPiece && quiet < lineWait {
		return nil, lineWait - quiet
	}
	return bytes.Clone(r.buf[:n]), 0
}

// sleep waits until there may be more to send: at most wait (0 for no
// bound), or until more is written and what goes with it has had linger to
// come.
func (r *recorder) sleep(wait time.Duration) {
	var timeout <-chan time.Time
	if wait > 0 {
		timeout = time.After(wait)
	}
	select {
	case <-r.done:
	case <-timeout:
	case <-r.wake:
		select {
		case <-r.done:
		case <-time.After(linger):
		}
	}
}

// post sends body to path under the run's kept log until the worker takes
// it, refuses it for good, or patience is out.
func (r *recorder) post(path string, body []byte, patience time.Duration) ([]byte, error) {
	// waited counts what each try can have taken, not the clock: a run may be
	// paused for hours in the middle of one, and the worker is not to blame.
	var waited time.Duration
	said := false
	for wait := 50 * time.Millisecond; ; wait = min(2*wait, 2*time.Second) {
		tried := time.Now()
		answer, err := r.try(path, body, waited < unknownFor)
		if err == nil {
			return answer, nil
		}
		if _, ok := errors.AsType[*errRefused](err); ok {
			return nil, err
		}
		waited += min(time.Since(tried), r.http.Timeout)
		if waited >= patience {
			return nil, fmt.Errorf("the worker did not take it for %v: %w", patience, err)
		}
		if !said && waited >= sayAfter {
			said = true
			r.say("waiting for the hotbed worker to take the output: %v", err)
		}
		wait = min(wait, patience-waited)
		time.Sleep(wait)
		waited += wait
	}
}

// try sends body to path once. mayLearn says a worker that does not know the
// run may yet.
func (r *recorder) try(path string, body []byte, mayLearn bool) ([]byte, error) {
	res, err := r.http.Post(r.base+path, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	if err != nil {
		return nil, err
	}
	why := fmt.Sprintf("%s: %s", res.Status, bytes.TrimSpace(answer))
	switch {
	case res.StatusCode < 300:
		return answer, nil
	case res.StatusCode >= 500, res.StatusCode == http.StatusNotFound && mayLearn:
		return nil, errors.New(why)
	}
	return nil, &errRefused{why}
}
