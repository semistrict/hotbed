package t3bridge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// fakeQueue is the controller's queue of launches, and T3 Code starting them.
type fakeQueue struct {
	T3Client
	mu       sync.Mutex
	pending  []int64
	claims   int
	started  []string
	reports  []*pb.ReportThreadLaunchRequest
	startErr func(title string) error
	// lost is how many reports fail to arrive.
	lost int
}

func (q *fakeQueue) ClaimThreadLaunch(context.Context, *pb.ClaimThreadLaunchRequest) (*pb.ClaimThreadLaunchResponse, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claims++
	if len(q.pending) == 0 {
		return &pb.ClaimThreadLaunchResponse{}, nil
	}
	id := q.pending[0]
	q.pending = q.pending[1:]
	return &pb.ClaimThreadLaunchResponse{
		Launch: &pb.ThreadLaunch{Id: id}, Watch: &pb.FailureWatch{Name: "w"}, Title: string(rune('a' + id - 1)),
	}, nil
}

func (q *fakeQueue) ReportThreadLaunch(_ context.Context, r *pb.ReportThreadLaunchRequest) (*pb.ReportThreadLaunchResponse, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lost > 0 {
		q.lost--
		return nil, errors.New("connection reset")
	}
	q.reports = append(q.reports, r)
	if r.Retry {
		q.pending = append(q.pending, r.Id)
	}
	return &pb.ReportThreadLaunchResponse{}, nil
}

func (q *fakeQueue) StartThread(_ context.Context, n NewThread) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.startErr != nil {
		if err := q.startErr(n.Title); err != nil {
			return "", err
		}
	}
	q.started = append(q.started, n.Title)
	return "thread-" + n.Title, nil
}

func (q *fakeQueue) ThreadStatus(_ context.Context, id string) (ThreadState, error) {
	return ThreadState{Exists: true, Link: "https://t3.test/" + id}, nil
}

func (q *fakeQueue) launcher() *launcher {
	return &launcher{
		host: "mac", t3: q, retry: time.Minute, wakes: make(chan struct{}, 1),
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: func(context.Context) (launchClient, error) { return q, nil },
	}
}

// One wake starts every thread waiting; one that cannot start holds back none.
func TestLauncherStartsAllThatWait(t *testing.T) {
	q := &fakeQueue{pending: []int64{1, 2, 3}, startErr: func(title string) error {
		if title == "b" {
			return errors.New("no T3 Code project matches")
		}
		return nil
	}}
	if err := q.launcher().drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q.started, []string{"a", "c"}) || len(q.reports) != 3 {
		t.Fatalf("started %v, reports %v", q.started, q.reports)
	}
	if r := q.reports[0]; r.ThreadId != "thread-a" || r.ThreadUrl != "https://t3.test/thread-a" || r.Error != "" {
		t.Errorf("report of the first = %v", r)
	}
	if r := q.reports[1]; r.ThreadId != "" || r.Retry || r.Error == "" {
		t.Errorf("report of the one that failed = %v", r)
	}
}

// While T3 Code is not running a launch goes back to waiting, tried again
// each minute rather than at once.
func TestLauncherWaitsForT3Code(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		down := true
		q := &fakeQueue{pending: []int64{1}, startErr: func(string) error {
			if down {
				return ErrT3NotRunning
			}
			return nil
		}}
		l := q.launcher()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go l.run(ctx)
		l.wake()
		synctest.Wait()
		if q.claims != 1 || len(q.reports) != 1 || !q.reports[0].Retry {
			t.Fatalf("claims = %d, reports %v; want one, to retry", q.claims, q.reports)
		}
		q.mu.Lock()
		down = false
		q.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		if !slices.Equal(q.started, []string{"a"}) {
			t.Fatalf("started %v once T3 Code ran", q.started)
		}
	})
}

// A thread started is reported until the controller has it, and never
// started again for a report lost.
func TestLauncherRepeatsALostReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &fakeQueue{pending: []int64{1}, lost: 2}
		if err := q.launcher().drain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(q.started) != 1 || len(q.reports) != 1 || q.reports[0].ThreadId != "thread-a" {
			t.Fatalf("started %v, reports %v", q.started, q.reports)
		}
	})
}

// Told to stop while a thread starts, the launcher still reports it.
func TestLauncherReportsAThreadStartedAsItStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	q := &fakeQueue{pending: []int64{1, 2}, startErr: func(string) error { cancel(); return nil }}
	_ = q.launcher().drain(ctx)
	if len(q.started) != 1 || len(q.reports) != 1 || q.reports[0].ThreadId != "thread-a" {
		t.Fatalf("started %v, reports %v", q.started, q.reports)
	}
}
