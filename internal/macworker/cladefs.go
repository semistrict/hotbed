package macworker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/semistrict/hotbed/internal/cladefsconf"
)

// On macOS, CladeFS.app owns the Mac's single cladefsd service and shared
// NVMe/RAM cache under ~/.cladefs/ (cladefsd.toml, secrets/, disk/part-cache,
// and the control gRPC socket at ~/.cladefs/cladefsd.sock). Hotbed's Mac worker
// (machined + hotbed serve) connects as a secondary client via machined's
// --cladefs-socket flag and hotbed serve's CladefsControlSock, never starting
// a second embedded cladefsd or second part cache. Whenever CladeFS.app stops
// or drains, Hotbed stops both hotbed serve and machined cleanly and waits to
// resume once CladeFS.app is serving again.

// externalCladefs describes the live CladeFS.app daemon that machined and
// hotbed serve attach to.
type externalCladefs struct {
	// socket is CladeFS.app's control gRPC socket (~/.cladefs/cladefsd.sock).
	socket string
	// bucket is the bucket URL from CladeFS.app's config ([bucket].url or
	// CLADEFSD_BUCKET).
	bucket string
	// secrets points at CladeFS.app's secrets and cladefsd.toml so hotbed
	// serve reports HeartbeatRequest.cladefs_store.
	secrets cladefsconf.Files
}

// cladefsHealthTimeout bounds a single gRPC Health/Check probe to CladeFS.app.
const cladefsHealthTimeout = 3 * time.Second

// probeCladefs checks whether CladeFS.app is installed, configured, and
// actively serving on ~/.cladefs/cladefsd.sock.
//
// When CladeFS.app is not yet ready (not installed, not configured, not
// running, or draining), probeCladefs returns waitReason != "" and err == nil
// so the Supervisor stays in the clean "waiting" state rather than entering
// error backoff.
func (s *Supervisor) probeCladefs(ctx context.Context) (externalCladefs, string, error) {
	p := s.Paths
	if p.CladefsApp == "" {
		return externalCladefs{}, "", errors.New("cannot locate ~/.cladefs directory")
	}
	sock := p.cladefsAppSocket()
	cfgPath := p.cladefsAppConfig()

	servingStatus, healthErr := checkCladefsHealth(ctx, sock)
	if healthErr != nil || servingStatus != healthpb.HealthCheckResponse_SERVING {
		if ctx.Err() != nil {
			return externalCladefs{}, "", ctx.Err()
		}
		return externalCladefs{}, s.cladefsWaitingReason(sock, cfgPath, servingStatus, healthErr), nil
	}

	tomlBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return externalCladefs{}, "CladeFS.app config missing (~/.cladefs/cladefsd.toml)", nil
		}
		return externalCladefs{}, "", fmt.Errorf("read %s: %w", cfgPath, err)
	}
	info := cladefsconf.ParseTOML(string(tomlBytes))
	bucket := info.BucketURL
	if bucket == "" {
		if rawEnv, envErr := os.ReadFile(p.cladefsAppEnv()); envErr == nil {
			if parsed, parseErr := cladefsconf.ParseEnv(string(rawEnv)); parseErr == nil {
				bucket = parsed.Get("CLADEFSD_BUCKET")
			}
		}
	}
	if bucket == "" {
		return externalCladefs{}, "CladeFS.app config names no bucket (~/.cladefs/cladefsd.toml)", nil
	}
	return externalCladefs{
		socket:  sock,
		bucket:  bucket,
		secrets: p.cladefsAppSecrets(info.MasterKeyFile),
	}, "", nil
}

func (s *Supervisor) cladefsWaitingReason(sock, cfgPath string, st healthpb.HealthCheckResponse_ServingStatus, healthErr error) string {
	if healthErr == nil && st == healthpb.HealthCheckResponse_NOT_SERVING {
		return "CladeFS.app is stopping or not ready"
	}
	if fileExists(cfgPath) {
		return "Open CladeFS.app to start the Mac worker"
	}
	if s.isCladefsAppInstalled() || fileExists(s.Paths.CladefsApp) {
		return "Configure CladeFS.app (~/.cladefs/cladefsd.toml)"
	}
	return "Install and open CladeFS.app to run the Mac worker"
}

func (s *Supervisor) isCladefsAppInstalled() bool {
	if s.CladefsAppInstalled != nil {
		return s.CladefsAppInstalled()
	}
	return defaultCladefsAppInstalled()
}

func defaultCladefsAppInstalled() bool {
	if fileExists("/Applications/CladeFS.app") {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return fileExists(filepath.Join(home, "Applications", "CladeFS.app"))
	}
	return false
}

func dialUnixGRPC(socket string) (*grpc.ClientConn, error) {
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	return grpc.NewClient("passthrough:///cladefsd",
		grpc.WithContextDialer(dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
}

func checkCladefsHealth(ctx context.Context, socket string) (healthpb.HealthCheckResponse_ServingStatus, error) {
	if _, err := os.Stat(socket); err != nil {
		return healthpb.HealthCheckResponse_UNKNOWN, err
	}
	conn, err := dialUnixGRPC(socket)
	if err != nil {
		return healthpb.HealthCheckResponse_UNKNOWN, err
	}
	defer conn.Close()

	cctx, cancel := context.WithTimeout(ctx, cladefsHealthTimeout)
	defer cancel()
	resp, err := healthpb.NewHealthClient(conn).Check(cctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		return healthpb.HealthCheckResponse_UNKNOWN, err
	}
	return resp.GetStatus(), nil
}

// watchCladefsHealth watches CladeFS.app's gRPC Health/Watch stream on socket
// and sends a single non-empty reason on the returned channel as soon as
// CladeFS.app transitions away from SERVING or closes the connection. When ctx
// is cancelled first, the channel stays silent so select loops never spuriously
// wake on cancellation.
func watchCladefsHealth(ctx context.Context, socket string) <-chan string {
	down := make(chan string, 1)
	notify := func(why string) {
		if ctx.Err() != nil {
			return
		}
		select {
		case down <- why:
		default:
		}
	}
	go func() {
		conn, err := dialUnixGRPC(socket)
		if err != nil {
			notify("CladeFS.app socket unavailable")
			return
		}
		defer conn.Close()

		hc := healthpb.NewHealthClient(conn)
		stream, err := hc.Watch(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			if status.Code(err) == codes.Unimplemented {
				pollCladefsHealth(ctx, hc, notify)
				return
			}
			notify("CladeFS.app stopped")
			return
		}
		for {
			resp, err := stream.Recv()
			if err != nil {
				if status.Code(err) == codes.Unimplemented {
					pollCladefsHealth(ctx, hc, notify)
					return
				}
				notify("CladeFS.app stopped")
				return
			}
			if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
				notify("CladeFS.app is stopping")
				return
			}
		}
	}()
	return down
}

func pollCladefsHealth(ctx context.Context, hc healthpb.HealthClient, notify func(string)) {
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cctx, cancel := context.WithTimeout(ctx, cladefsHealthTimeout)
		resp, err := hc.Check(cctx, &healthpb.HealthCheckRequest{})
		cancel()
		if err != nil {
			notify("CladeFS.app stopped")
			return
		}
		if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			notify("CladeFS.app is stopping")
			return
		}
	}
}

// removeOwnBucket removes the bucket of its own, and its disk, a machined an
// older daemon started kept its cells in (Paths.ownBucket), once machined
// serves against CladeFS.app: nothing reads it then.
func (s *Supervisor) removeOwnBucket() {
	s.removeLegacyDir(s.Paths.ownBucket(), "the cladefs bucket of its own an older daemon's machined kept its cells in")
}

// removeLegacyCladefs removes the duplicate embedded cladefsd directory
// (~/.hotbed/machined/cladefs) an older daemon maintained, once machined is
// actively serving against CladeFS.app's single shared cache.
func (s *Supervisor) removeLegacyCladefs() {
	s.removeLegacyDir(s.Paths.Cladefs, "the legacy embedded cladefsd directory replaced by CladeFS.app")
}

func (s *Supervisor) removeLegacyDir(dir, what string) {
	if dir == "" {
		return
	}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return
	}
	start := time.Now()
	if err := os.RemoveAll(dir); err != nil {
		s.Log.Warn("macworker: remove "+what, "dir", dir, "err", err)
		return
	}
	s.Log.Info("macworker: removed "+what, "dir", dir, "took", time.Since(start))
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
