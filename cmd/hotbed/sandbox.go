package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// Service-only API. Do not bind a build session, read a user's Hotbed
// credentials, follow redirects, or pass secrets in CLI arguments.
type sandboxCmd struct {
	Operation string `arg:"" enum:"create,inspect,renew,exec,stop,migrate,proxy" help:"create, inspect, renew, exec, stop, migrate or proxy."`
	ID        string `arg:"" help:"Unique boot nonce (32 lowercase hex digits)."`
	Port      uint16 `help:"Declared guest port for proxy."`
	Socket    string `help:"Private local Unix socket for HTTP/WebSocket proxy."`
}

func (c *sandboxCmd) Exec(context.Context, deps) (any, error) { return nil, nil }
func (c *sandboxCmd) Raw(ctx context.Context, d deps) (int, bool, error) {
	key := d.getenv("HOTBED_SANDBOX_KEY")
	if !regexp.MustCompile("^[a-f0-9]{64}$").MatchString(key) || !regexp.MustCompile("^[a-f0-9]{32}$").MatchString(c.ID) {
		return 2, false, fmt.Errorf("expected a 32-hex sandbox ID and 64-hex HOTBED_SANDBOX_KEY")
	}
	origin, err := d.controller()
	if err != nil {
		return 1, false, err
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return 2, false, fmt.Errorf("set HOTBED_CONTROLLER to the sandbox HTTPS origin")
	}
	u.Path = "/v1/sandboxes/" + c.ID + "/"
	client := &http.Client{Transport: d.http.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if c.Operation == "proxy" {
		if c.Port == 0 || c.Port == 80 || c.Socket == "" {
			return 2, false, fmt.Errorf("proxy requires --port and --socket")
		}
		u.Path += fmt.Sprintf("ports/%d", c.Port)
		return 0, false, serveSandboxProxy(ctx, u, key, c.Socket, client.Transport)
	}
	u.Path += c.Operation
	method := http.MethodPost
	var input io.Reader = d.stdin
	switch c.Operation {
	case "inspect":
		method = http.MethodGet
		input = nil
	case "stop":
		input = nil
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), input)
	if err != nil {
		return 1, false, err
	}
	req.Header.Set("X-Sandbox-Key", key)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return 1, false, fmt.Errorf("sandbox request failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 && res.StatusCode != 204 {
		return 1, false, fmt.Errorf("sandbox %s returned HTTP %d", c.Operation, res.StatusCode)
	}
	if c.Operation == "exec" && !d.output.JSON {
		data, err := io.ReadAll(res.Body)
		var out pb.SandboxExecResult
		if err != nil || protojson.Unmarshal(data, &out) != nil {
			return 1, false, fmt.Errorf("invalid sandbox exec response")
		}
		if _, err = io.WriteString(d.stdout, out.Stdout); err != nil {
			return 1, true, err
		}
		if _, err = io.WriteString(d.stderr, out.Stderr); err != nil {
			return 1, true, err
		}
		if out.ExitCode < 0 || out.ExitCode > 255 {
			return 1, true, nil
		}
		return int(out.ExitCode), true, nil
	}
	_, err = io.Copy(d.stdout, res.Body)
	return 0, true, err
}

func serveSandboxProxy(ctx context.Context, upstream *url.URL, key, socket string, tr http.RoundTripper) error {
	info, err := os.Stat(filepath.Dir(socket))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("use a socket in a private (0700) directory")
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer l.Close()
	proxy := &httputil.ReverseProxy{Transport: tr, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(upstream)
		r.Out.Header.Set("X-Sandbox-Key", key)
	}}
	srv := http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, part := range strings.Split(r.URL.Path, "/") {
			if part == ".." || part == "." || strings.Contains(part, "\\") {
				w.WriteHeader(400)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})}
	stop := context.AfterFunc(ctx, func() { srv.Close() })
	defer stop()
	if err = srv.Serve(l); err != http.ErrServerClosed {
		return err
	}
	return nil
}
