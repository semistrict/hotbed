package t3bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

const (
	// launchTimeout bounds starting one thread, whose worktree may be of a
	// large repo. The controller gives a claimed launch longer
	// (CLAIM_TIMEOUT_MS), so one still being started is never handed out again.
	launchTimeout = 5 * time.Minute
	reportTimeout = 20 * time.Second
	// DefaultLaunchRetry is how soon the launcher tries again when the
	// controller or T3 Code could not be reached.
	DefaultLaunchRetry = time.Minute
)

// launchClient is the controller's half of a launch.
type launchClient interface {
	ClaimThreadLaunch(context.Context, *pb.ClaimThreadLaunchRequest) (*pb.ClaimThreadLaunchResponse, error)
	ReportThreadLaunch(context.Context, *pb.ReportThreadLaunchRequest) (*pb.ReportThreadLaunchResponse, error)
}

// launcher starts the T3 Code threads that failure watches ask of this
// machine. The controller holds the queue: a frame on the bridge's WebSocket
// only wakes the launcher, which claims launches one at a time until none is
// left, so none is lost while this machine sleeps and none starts twice.
type launcher struct {
	host   string
	client func(context.Context) (launchClient, error)
	t3     T3Client
	retry  time.Duration
	log    *slog.Logger
	wakes  chan struct{}
}

func newLauncher(cfg Config, log *slog.Logger) *launcher {
	host, _ := os.Hostname()
	retry := cfg.LaunchRetry
	if retry <= 0 {
		retry = DefaultLaunchRetry
	}
	return &launcher{
		host: host, t3: cfg.T3, retry: retry, log: log,
		wakes:  make(chan struct{}, 1),
		client: func(ctx context.Context) (launchClient, error) { return cfg.launchClient(ctx, host) },
	}
}

func (cfg Config) launchClient(ctx context.Context, host string) (launchClient, error) {
	conn, err := cfg.dial(ctx, host)
	if err != nil {
		return nil, err
	}
	return hotbedv1connect.NewFailureWatchServiceClient(conn), nil
}

// wake has run claim what waits; it never blocks.
func (l *launcher) wake() {
	select {
	case l.wakes <- struct{}{}:
	default:
	}
}

// run starts threads, when woken, until ctx ends. A thread being started then
// is still finished and reported.
func (l *launcher) run(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wakes:
		case <-retry:
		}
		retry = nil
		if err := l.drain(ctx); err != nil && ctx.Err() == nil {
			l.log.Warn("t3-bridge could not start the threads waiting; trying again", "in", l.retry, "err", err)
			retry = time.After(l.retry)
		}
	}
}

// drain starts every thread waiting. It fails when the controller or T3 Code
// cannot be reached: what is left still waits.
func (l *launcher) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		client, err := l.client(ctx)
		if err != nil {
			return err
		}
		claimCtx, cancel := context.WithTimeout(ctx, reportTimeout)
		res, err := client.ClaimThreadLaunch(claimCtx, &pb.ClaimThreadLaunchRequest{Host: l.host})
		cancel()
		if err != nil {
			return fmt.Errorf("claim a thread launch: %w", err)
		}
		if res.GetLaunch() == nil {
			return nil
		}
		if err := l.launch(ctx, client, res); err != nil {
			return err
		}
	}
	return nil
}

func (l *launcher) launch(ctx context.Context, client launchClient, c *pb.ClaimThreadLaunchResponse) error {
	w := c.GetWatch()
	// Claimed, it is this daemon's to finish, even one told to stop.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchTimeout)
	defer cancel()
	id, startErr := l.t3.StartThread(startCtx, NewThread{
		ProjectDir: w.GetDir(), Base: w.GetBase(), Title: c.GetTitle(), Message: c.GetMessage(),
		Provider: w.GetProvider(), Model: w.GetModel(), Options: w.GetOptions(),
	})
	report := &pb.ReportThreadLaunchRequest{Id: c.GetLaunch().GetId(), ThreadId: id}
	if startErr != nil {
		report.Error = startErr.Error()
		report.Retry = errors.Is(startErr, ErrT3NotRunning)
		l.log.Warn("t3-bridge could not start a thread", "watch", w.GetName(), "launch", report.Id, "err", startErr)
	} else {
		// The thread runs whether or not its link is known.
		if st, err := l.t3.ThreadStatus(startCtx, id); err == nil {
			report.ThreadUrl = st.Link
		}
		l.log.Info("t3-bridge started a thread", "watch", w.GetName(), "launch", report.Id, "thread", id)
	}
	if err := l.report(ctx, client, report); err != nil {
		return err
	}
	if report.Retry {
		return startErr
	}
	return nil
}

// report tells the controller how a launch went, trying until it has or ctx
// ends: an unreported thread would be counted as never started.
func (l *launcher) report(ctx context.Context, client launchClient, r *pb.ReportThreadLaunchRequest) error {
	for {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
		_, err := client.ReportThreadLaunch(callCtx, r)
		cancel()
		if err == nil {
			return nil
		}
		if api.CodeOf(err) == api.CodeNotFound {
			return nil // its watch was removed meanwhile
		}
		l.log.Warn("t3-bridge could not report a thread launch", "launch", r.Id, "thread", r.ThreadId, "err", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(l.retry):
		}
		// The token may have expired since.
		if fresh, err := l.client(ctx); err == nil {
			client = fresh
		}
	}
}
