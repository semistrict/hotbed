package guestd

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
)

func TestIsTransientResetMatchesConnectUnavailableEOF(t *testing.T) {
	for _, err := range []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		syscall.ECONNRESET,
		connect.NewError(connect.CodeUnavailable, "unexpected EOF"),
		connect.NewError(connect.CodeUnavailable, "read: connection reset by peer"),
		connect.NewError(connect.CodeUnavailable, "write: broken pipe"),
	} {
		if !isTransientReset(err) {
			t.Errorf("isTransientReset(%v) = false, want true", err)
		}
	}
	for _, err := range []error{
		nil,
		errors.New("plain error"),
		connect.NewError(connect.CodeNotFound, "command not found"),
		connect.NewError(connect.CodeInvalidArgument, "unexpected EOF"),
	} {
		if isTransientReset(err) {
			t.Errorf("isTransientReset(%v) = true, want false", err)
		}
	}
}

// A wedged guest VM whose vsock accepts connections but never answers must not
// hang unary guestd control RPCs (like StartCommand called from Engine.admit)
// indefinitely when the caller passes a context without a deadline (board 15777).
func TestClientUnaryCallsTimeoutWhenCallerHasNoDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(release)
		_ = srv.Close()
	})

	client := NewClient(func(ctx context.Context, _ uint32) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	})
	client.SetUnaryTimeout(120 * time.Millisecond)

	start := time.Now()
	_, err = client.StartCommand(context.Background(), &guestdv1.StartCommandRequest{Id: "cmd-hung"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("StartCommand against hung guest succeeded, want deadline exceeded")
	}
	if connect.CodeOf(err) != connect.CodeDeadlineExceeded && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StartCommand err = %v (code %v), want deadline exceeded", err, connect.CodeOf(err))
	}
	if elapsed > 2*time.Second {
		t.Fatalf("StartCommand took %v, expected fallback timeout ~120ms", elapsed)
	}

	// An explicit caller deadline longer than unaryTimeout is preserved rather
	// than shortened.
	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = client.Health(ctx)
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("Health against hung guest succeeded, want deadline exceeded")
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("Health with explicit 350ms deadline returned too early (%v); fallback timeout overwrote caller deadline", elapsed)
	}
}
