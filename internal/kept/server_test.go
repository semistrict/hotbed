package kept

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/cmdlog"
	"github.com/semistrict/hotbed/internal/cmdprogress"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

type noopProgressHandler struct{}

func (noopProgressHandler) GetProgress(string) (*pb.CommandProgress, bool, error) {
	return nil, false, nil
}

func (noopProgressHandler) UpdateProgress(string, cmdprogress.Update) (*pb.CommandProgress, error) {
	return &pb.CommandProgress{}, nil
}

// TestHandlerReplyWriteTimeoutReleasesUnreadSocket verifies that a guest
// pipelining /kept requests without reading replies cannot pin Admit's transfer
// guard for cmdprogress.Server's full 2-minute WriteTimeout (#20140).
func TestHandlerReplyWriteTimeoutReleasesUnreadSocket(t *testing.T) {
	t.Parallel()

	sockDir, err := os.MkdirTemp("/tmp", "hb-kept-wd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := cmdprogress.Start(cmdprogress.Config{
		StateDir: sockDir,
		Handler:  noopProgressHandler{},
	})
	if err != nil {
		t.Fatalf("cmdprogress.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	log := NewLog(filepath.Join(t.TempDir(), "kept.log"), cmdlog.Limit{}, 0, nil)
	t.Cleanup(func() { _ = log.Close() })

	var inflight atomic.Int32
	var admitted atomic.Int32
	h := &Handler{
		Log:               log,
		ReplyWriteTimeout: 150 * time.Millisecond,
		Admit: func() (func(), error) {
			admitted.Add(1)
			inflight.Add(1)
			return func() { inflight.Add(-1) }, nil
		},
	}

	tok := cmdprogress.NewToken()
	srv.Register(tok, "cmd-unread")
	srv.Mount(tok, strings.TrimPrefix(Path, "/"), h)

	conn, err := net.Dial("unix", srv.SockPath())
	if err != nil {
		t.Fatalf("dial unix %s: %v", srv.SockPath(), err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.SetReadBuffer(4096)
	}

	// Pipeline requests on a single Unix socket without reading any response
	// until the server's reply buffer fills, Flush hits ReplyWriteTimeout
	// (150ms), and net/http tears down the stalled connection.
	const maxReqs = 30000
	req := []byte(fmt.Sprintf("POST /v1/progress/%s/kept/bad HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n", tok))
	writerDone := make(chan error, 1)
	go func() {
		var werr error
		for i := 0; i < maxReqs; i++ {
			if _, werr = conn.Write(req); werr != nil {
				break
			}
		}
		writerDone <- werr
	}()

	select {
	case werr := <-writerDone:
		if werr == nil {
			t.Fatalf("sent all %d pipelined requests without server closing stalled unread socket", maxReqs)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("stalled unread socket stayed open >5s (admitted=%d, inflight=%d); expected ReplyWriteTimeout tear-down",
			admitted.Load(), inflight.Load())
	}

	releaseDeadline := time.Now().Add(2 * time.Second)
	for inflight.Load() > 0 {
		if time.Now().After(releaseDeadline) {
			t.Fatalf("inflight transfers still %d after connection closed (admitted=%d)",
				inflight.Load(), admitted.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if admitted.Load() == 0 {
		t.Fatal("expected at least one admitted request before write timeout")
	}

	// Verify healthy keep-alive requests on a separate connection succeed across
	// pauses longer than ReplyWriteTimeout (cmdprogress.Server refreshes the
	// conn's WriteTimeout per request, and Handler sets a fresh reply deadline).
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", srv.SockPath())
			},
		},
	}
	t.Cleanup(client.CloseIdleConnections)
	for i := 0; i < 2; i++ {
		if i == 1 {
			time.Sleep(200 * time.Millisecond)
		}
		resp, err := client.Post(fmt.Sprintf("http://unix/v1/progress/%s/kept?id=ok-%d", tok, i), "text/plain", strings.NewReader("echo hi"))
		if err != nil {
			t.Fatalf("healthy request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("healthy request %d status = %d, want 200", i, resp.StatusCode)
		}
	}
}
