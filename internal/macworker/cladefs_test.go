package macworker

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/semistrict/hotbed/internal/cladefsconf"
)

// fakeCladefsApp runs a real gRPC Health server on a Unix socket (symlinked at
// <cladefsApp>/cladefsd.sock, matching CladeFS.app's App Group symlink) plus
// cladefsd.toml and secrets/.
type fakeCladefsApp struct {
	dir        string
	targetSock string
	sockLink   string
	srv        *grpc.Server
	health     *health.Server
}

func startFakeCladefsApp(t *testing.T, dir, bucket string) *fakeCladefsApp {
	t.Helper()
	writeFakeCladefsConfig(t, dir, bucket)
	app := &fakeCladefsApp{
		dir:        dir,
		targetSock: filepath.Join(dir, "c.sock"),
		sockLink:   filepath.Join(dir, "cladefsd.sock"),
	}
	app.start(t)
	t.Cleanup(app.stop)
	return app
}

func writeFakeCladefsConfig(t *testing.T, dir, bucket string) {
	t.Helper()
	secretsDir := filepath.Join(dir, "secrets")
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(secretsDir, "master-key")
	if err := os.WriteFile(keyPath, []byte("0123abcd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Match CladeFS.app: CLADEFSD_TOKEN is stripped from secrets/cladefsd.env
	// and kept in cladefsd.toml as [daemon].token.
	envText := "CLADEFSD_BUCKET=" + bucket + "\nAWS_ACCESS_KEY_ID=\"AKID\"\nAWS_SECRET_ACCESS_KEY=secret\n"
	if err := os.WriteFile(filepath.Join(secretsDir, "cladefsd.env"), []byte(envText), 0o600); err != nil {
		t.Fatal(err)
	}
	tomlText := "[daemon]\ntoken = 7\n\n[bucket]\nurl = \"" + bucket + "\"\n\n[kms]\nmaster_key_file = \"" + keyPath + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "cladefsd.toml"), []byte(tomlText), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (a *fakeCladefsApp) start(t *testing.T) {
	t.Helper()
	_ = os.Remove(a.targetSock)
	_ = os.Remove(a.sockLink)
	ln, err := net.Listen("unix", a.targetSock)
	if err != nil {
		t.Fatalf("listen %s: %v", a.targetSock, err)
	}
	if err := os.Symlink(a.targetSock, a.sockLink); err != nil {
		ln.Close()
		t.Fatalf("symlink %s -> %s: %v", a.sockLink, a.targetSock, err)
	}
	srv := grpc.NewServer()
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, hs)
	a.srv = srv
	a.health = hs
	go func() { _ = srv.Serve(ln) }()
}

func (a *fakeCladefsApp) setNotServing() {
	if a.health != nil {
		a.health.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	}
}

func (a *fakeCladefsApp) stop() {
	if a.health != nil {
		a.health.Shutdown()
	}
	if a.srv != nil {
		a.srv.Stop()
		a.srv = nil
	}
	_ = os.Remove(a.sockLink)
	_ = os.Remove(a.targetSock)
}

func TestProbeCladefsStates(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hbcf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	p := NewPaths(base)
	p.CladefsApp = filepath.Join(base, "cladefs-app")

	installed := false
	sup := &Supervisor{
		Paths:               p,
		CladefsAppInstalled: func() bool { return installed },
	}

	// 1. Neither CladeFS.app nor ~/.cladefs exists.
	_, wait, err := sup.probeCladefs(t.Context())
	if err != nil || !strings.Contains(wait, "Install and open CladeFS.app") {
		t.Fatalf("probe(not installed) = (%q, %v), want install guidance", wait, err)
	}

	// 2. CladeFS.app installed, not yet configured.
	installed = true
	_, wait, err = sup.probeCladefs(t.Context())
	if err != nil || !strings.Contains(wait, "Configure CladeFS.app") {
		t.Fatalf("probe(not configured) = (%q, %v), want configure guidance", wait, err)
	}

	// 3. Configured (~/.cladefs/cladefsd.toml exists), not running.
	writeFakeCladefsConfig(t, p.CladefsApp, "s3://cells/v1")
	_, wait, err = sup.probeCladefs(t.Context())
	if err != nil || !strings.Contains(wait, "Open CladeFS.app") {
		t.Fatalf("probe(not running) = (%q, %v), want open guidance", wait, err)
	}

	// 4. Running and SERVING via symlinked socket.
	app := startFakeCladefsApp(t, p.CladefsApp, "s3://cells/v1")
	ext, wait, err := sup.probeCladefs(t.Context())
	if err != nil || wait != "" {
		t.Fatalf("probe(serving) = (%+v, %q, %v), want ready", ext, wait, err)
	}
	if ext.socket != p.cladefsAppSocket() || ext.bucket != "s3://cells/v1" {
		t.Fatalf("probe(serving) = %+v, want socket=%s bucket=s3://cells/v1", ext, p.cladefsAppSocket())
	}
	// Secrets read through cladefsconf include CLADEFSD_TOKEN from cladefsd.toml,
	// matching a cluster secret that carries CLADEFSD_TOKEN=7 in cladefsd-env.
	gotSec, err := ext.secrets.Read()
	if err != nil {
		t.Fatalf("read CladeFS.app secrets: %v", err)
	}
	gotStore, err := gotSec.Store()
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	wantStore, err := (cladefsconf.Secrets{
		Env:       "CLADEFSD_BUCKET=s3://cells/v1\nCLADEFSD_TOKEN=7\nAWS_ACCESS_KEY_ID=AKID\nAWS_SECRET_ACCESS_KEY=secret\n",
		MasterKey: []byte("0123abcd\n"),
	}).Store()
	if err != nil {
		t.Fatal(err)
	}
	if gotStore.GetSecretsDigest() != wantStore.GetSecretsDigest() {
		t.Fatalf("CladeFS.app digest = %s, want %s", gotStore.GetSecretsDigest(), wantStore.GetSecretsDigest())
	}

	// 5. Draining (NOT_SERVING).
	app.setNotServing()
	_, wait, err = sup.probeCladefs(t.Context())
	if err != nil || !strings.Contains(wait, "stopping or not ready") {
		t.Fatalf("probe(not serving) = (%q, %v), want stopping/not ready", wait, err)
	}
}
