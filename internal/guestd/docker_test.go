package guestd

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDockerManagerOnDemandStartBridgeAndShutdown(t *testing.T) {
	// Use a short /tmp dir so Unix socket paths stay well below macOS's
	// 104-byte sockaddr_un.sun_path limit (t.TempDir() embeds the full test name).
	dir, err := os.MkdirTemp("/tmp", "hb-dock-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	pubSock := filepath.Join(dir, "d.sock")
	stateDir := filepath.Join(dir, "st")
	cdSock := filepath.Join(dir, "cd.sock")

	var (
		cdStarts atomic.Int32
		ddStarts atomic.Int32
		mu       sync.Mutex
		cdLn     net.Listener
		ddSrv    *http.Server
		ddLn     net.Listener
	)

	mgr, err := NewDockerManager(DockerManagerConfig{
		PublicSock:     pubSock,
		StateDir:       stateDir,
		ContainerdSock: cdSock,
		startContainerd: func(_ context.Context, sockPath, _ string) (*managedDaemon, error) {
			cdStarts.Add(1)
			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				return nil, err
			}
			done := make(chan struct{})
			mu.Lock()
			cdLn = ln
			mu.Unlock()
			go func() {
				defer close(done)
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					_ = c.Close()
				}
			}()
			return &managedDaemon{name: "fake-containerd", done: done}, nil
		},
		startDockerd: func(_ context.Context, sockPath, _, _, _ string) (*managedDaemon, error) {
			ddStarts.Add(1)
			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				return nil, err
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/_ping", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "OK")
			})
			mux.HandleFunc("/version", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"Version":"26.1.5-test"}`)
			})
			srv := &http.Server{Handler: mux}
			done := make(chan struct{})
			mu.Lock()
			ddLn = ln
			ddSrv = srv
			mu.Unlock()
			go func() {
				defer close(done)
				_ = srv.Serve(ln)
			}()
			return &managedDaemon{name: "fake-dockerd", done: done}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewDockerManager: %v", err)
	}
	if mgr == nil {
		t.Fatal("expected non-nil DockerManager")
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- mgr.Serve(ctx) }()

	// Wait for public socket to appear; daemons must NOT have started yet.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(pubSock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cdStarts.Load() != 0 || ddStarts.Load() != 0 {
		t.Fatalf("daemons started eagerly before first connection: cd=%d dd=%d", cdStarts.Load(), ddStarts.Load())
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", pubSock)
			},
		},
	}

	// Concurrent first requests should serialize startup and start each daemon once.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get("http://docker/version")
			if err != nil {
				errs <- err
				return
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				errs <- err
				return
			}
			if string(body) != `{"Version":"26.1.5-test"}` {
				errs <- io.ErrUnexpectedEOF
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent docker request failed: %v", err)
	}
	if cdStarts.Load() != 1 || ddStarts.Load() != 1 {
		t.Fatalf("expected single on-demand start, got cd=%d dd=%d", cdStarts.Load(), ddStarts.Load())
	}

	// Simulate dockerd crash: next request transparently restarts dockerd without restarting containerd.
	mu.Lock()
	_ = ddSrv.Close()
	_ = ddLn.Close()
	mu.Unlock()
	time.Sleep(50 * time.Millisecond)

	resp, err := client.Get("http://docker/version")
	if err != nil {
		t.Fatalf("request after dockerd crash failed: %v", err)
	}
	_ = resp.Body.Close()
	if cdStarts.Load() != 1 || ddStarts.Load() != 2 {
		t.Fatalf("expected dockerd restart only, got cd=%d dd=%d", cdStarts.Load(), ddStarts.Load())
	}

	// Clean up fake listeners before Stop (fake daemons have nil exec.Cmd).
	mu.Lock()
	if ddSrv != nil {
		_ = ddSrv.Close()
	}
	if ddLn != nil {
		_ = ddLn.Close()
	}
	if cdLn != nil {
		_ = cdLn.Close()
	}
	mu.Unlock()

	cancel()
	mgr.Stop(context.Background())
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}
	if _, err := os.Stat(pubSock); !os.IsNotExist(err) {
		t.Fatalf("public socket still exists after Stop: %v", err)
	}
}
