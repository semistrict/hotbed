package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/macworker"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/update"
)

const (
	defaultUpgradeInterval = time.Minute
	selfUpgradeRPCTimeout  = 30 * time.Second
)

// runSelfUpgradeLoop follows the controller's build when the daemon's worker is
// not running (board 14918). While the worker is running, hotbed serve manages
// its own upgrade window so active builds and shells are not interrupted; when
// a bad supervisor build prevents machined or the worker from starting, this
// loop lets the daemon install a pushed fix and restart itself.
func (d *Daemon) runSelfUpgradeLoop(ctx context.Context) {
	interval := d.cfg.UpgradeInterval
	if interval <= 0 {
		interval = defaultUpgradeInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if d.Snapshot().Worker.State == "running" {
			continue
		}
		upgraded, err := d.checkSelfUpgrade(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			d.log.Warn("daemon: self-upgrade check failed", "err", err)
			continue
		}
		if upgraded {
			d.Restart()
			return
		}
	}
}

func (d *Daemon) selfUpgradeTarget(ctx context.Context) (baseURL, token, nodeID, host string, ok bool) {
	if cfg, err := statedir.Load(macworker.NewPaths(d.baseDir).Worker); err == nil && cfg.Worker != nil {
		if ctrl := strings.TrimSpace(cfg.Worker.Controller); ctrl != "" {
			if base, berr := api.ControllerBaseURL(ctrl); berr == nil {
				return base, cfg.Worker.Token, cfg.Worker.NodeID, cfg.Worker.Host, true
			}
		}
	}
	if d.cfg.ControllerFunc == nil {
		return "", "", "", "", false
	}
	ctrl, err := d.cfg.ControllerFunc()
	if err != nil || strings.TrimSpace(ctrl) == "" {
		return "", "", "", "", false
	}
	base, err := api.ControllerBaseURL(ctrl)
	if err != nil {
		return "", "", "", "", false
	}
	if d.cfg.TokenFunc != nil {
		if tok, terr := d.cfg.TokenFunc(ctx, base); terr == nil {
			token = tok
		}
	}
	return base, token, "", "", true
}

func (d *Daemon) checkSelfUpgrade(ctx context.Context) (bool, error) {
	if d.cfg.Build <= 0 || d.cfg.Exe == "" {
		return false, nil
	}
	base, token, nodeID, host, ok := d.selfUpgradeTarget(ctx)
	if !ok {
		return false, nil
	}

	hc := d.cfg.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	var interceptors []connect.ClientInterceptor
	if token != "" {
		interceptors = append(interceptors, api.AuthInterceptor(token, nodeID, host))
	}
	cluster, _, err := api.Controller(base, hc, interceptors...)
	if err != nil {
		return false, err
	}

	rctx, cancel := context.WithTimeout(ctx, selfUpgradeRPCTimeout)
	defer cancel()
	b, err := cluster.GetBuild(rctx, &pb.GetBuildRequest{Os: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return false, err
	}
	if b == nil || b.Number <= 0 || d.cfg.Build >= b.Number {
		return false, nil
	}
	if b.Sha256 == "" {
		return false, fmt.Errorf("build %d has no sha256 checksum", b.Number)
	}
	if update.Matches(d.cfg.Exe, b.Sha256) {
		d.log.Info("daemon: controller build already on disk while worker not running; restarting", "build", b.Number, "was", d.cfg.Build)
		return true, nil
	}

	var downloadURL string
	var dlClient *http.Client
	var sendAuth bool
	if b.DownloadUrl != "" {
		u, uerr := url.Parse(b.DownloadUrl)
		if uerr != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return false, fmt.Errorf("build %d has invalid download URL %q", b.Number, b.DownloadUrl)
		}
		downloadURL = b.DownloadUrl
		dlClient = d.cfg.DownloadClient
		if dlClient == nil {
			dlClient = &http.Client{Timeout: 10 * time.Minute}
		}
	} else if b.Path != "" {
		downloadURL = base + b.Path
		dlClient = hc
		sendAuth = token != ""
	} else {
		return false, fmt.Errorf("build %d has neither download_url nor path", b.Number)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return false, err
	}
	if sendAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := dlClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("GET %s: %s", downloadURL, resp.Status)
	}
	if err := update.Install(resp.Body, b.Sha256, d.cfg.Exe); err != nil {
		return false, err
	}
	d.log.Info("daemon: installed controller build while worker not running; restarting", "build", b.Number, "was", d.cfg.Build, "source", downloadURL)
	return true, nil
}
