//go:build linux

package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/update/updatetest"
	"github.com/semistrict/hotbed/internal/worker"
)

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type fakeProvisionCluster struct {
	hotbedv1connect.UnimplementedClusterServiceHandler
	buildNum       int64
	hotbedPayload  []byte
	guestdPayload  []byte
	machinedBytes  []byte
	fcBytes        []byte
	kernelBytes    []byte
	cladefsdBin    string
	fcBin          string
	baseURL        string
	cladefsEnv     string
	masterKey      string
	sawJoinToken   string
	sawWorkerToken string
}

func (f *fakeProvisionCluster) Join(_ context.Context, _ *pb.JoinRequest) (*pb.JoinResponse, error) {
	return &pb.JoinResponse{
		ClusterId:   "cluster-1",
		WorkerToken: "hbw_node_secret",
		Node:        &pb.Node{Id: "w1", Hostname: "fresh-box"},
	}, nil
}

func (f *fakeProvisionCluster) GetBuild(_ context.Context, req *pb.GetBuildRequest) (*pb.Build, error) {
	if req.GetOs() != "linux" {
		return nil, api.Errorf(api.CodeNotFound, "unsupported os %s", req.GetOs())
	}
	return &pb.Build{
		Number:      f.buildNum,
		Sha256:      sha256Hex(f.hotbedPayload),
		DownloadUrl: f.baseURL + "/assets/hotbed",
		Guestd: &pb.ManagedArtifact{
			Url:     f.baseURL + "/assets/hotbed-guestd",
			Sha256:  sha256Hex(f.guestdPayload),
			Version: fmt.Sprintf("build-%d", f.buildNum),
		},
	}, nil
}

func (f *fakeProvisionCluster) GetWorkerConfig(_ context.Context, req *pb.GetWorkerConfigRequest) (*pb.GetWorkerConfigResponse, error) {
	arch := goruntime.GOARCH
	eff := &pb.WorkerConfig{
		Node:     req.GetNode(),
		Revision: 12,
		System: &pb.WorkerSystemConfig{
			CladefsdBin:    proto.String(f.cladefsdBin),
			FirecrackerBin: proto.String(f.fcBin),
			Cladefsd: map[string]*pb.ManagedArtifact{
				arch: {Url: f.baseURL + "/assets/machined", Sha256: sha256Hex(f.machinedBytes), Version: "cladefs-v9"},
			},
			Firecracker: map[string]*pb.ManagedArtifact{
				arch: {Url: f.baseURL + "/assets/firecracker", Sha256: sha256Hex(f.fcBytes), Version: "fc-v9"},
			},
		},
		Vm: &pb.WorkerVMConfig{
			TenantId: proto.Uint64(7),
			Kernels: map[string]*pb.ManagedArtifact{
				arch: {Url: f.baseURL + "/assets/vmlinux", Sha256: sha256Hex(f.kernelBytes), Version: "cladefs-v9"},
			},
		},
	}
	return &pb.GetWorkerConfigResponse{Defaults: eff, Effective: eff}, nil
}

func (f *fakeProvisionCluster) GetCladefsSecrets(_ context.Context, _ *pb.GetCladefsSecretsRequest) (*pb.CladefsSecrets, error) {
	return &pb.CladefsSecrets{
		CladefsdEnv: f.cladefsEnv,
		MasterKey:   f.masterKey,
	}, nil
}

func TestProvisionLinuxEndToEnd(t *testing.T) {
	root := t.TempDir()
	// Make root trusted for ensureTrustedInstallDir (owned by current uid, 0755).
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	prevMetaDir := linuxMetaDir
	linuxMetaDir = filepath.Join(root, "etc", "hotbed")
	t.Cleanup(func() { linuxMetaDir = prevMetaDir })

	machinedBin := filepath.Join(root, "usr", "local", "bin", "machined")
	fcBin := filepath.Join(root, "usr", "local", "bin", "firecracker")
	hotbedBin := filepath.Join(root, "usr", "local", "bin", "hotbed")
	guestdBin := filepath.Join(root, "usr", "local", "bin", "hotbed-guestd")

	cluster := &fakeProvisionCluster{
		buildNum:      505,
		hotbedPayload: updatetest.Binary("hotbed-build-505"),
		guestdPayload: []byte("guestd-505"),
		machinedBytes: []byte("machined-v9-binary"),
		fcBytes:       []byte("firecracker-v9-binary"),
		kernelBytes:   []byte("vmlinux-v9-image"),
		cladefsdBin:   machinedBin,
		fcBin:         fcBin,
		cladefsEnv:    "CLADEFSD_BUCKET=s3://hotbed-cells\nCLADEFSD_TOKEN=42\nAWS_ACCESS_KEY_ID=abc\n",
		masterKey:     "0123456789abcdef0123456789abcdef",
	}

	rpcSrv := httpx.NewServer()
	hotbedv1connect.RegisterClusterServiceHandler(rpcSrv, cluster)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcSrv)
	mux.HandleFunc("/assets/hotbed", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cluster.hotbedPayload) })
	mux.HandleFunc("/assets/hotbed-guestd", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cluster.guestdPayload) })
	mux.HandleFunc("/assets/machined", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cluster.machinedBytes) })
	mux.HandleFunc("/assets/firecracker", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cluster.fcBytes) })
	mux.HandleFunc("/assets/vmlinux", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cluster.kernelBytes) })

	handler := httpx.WithStaticPeer(httpx.Peer{NodeID: "w1", Hostname: "fresh-box"}, mux)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/hotbed.v1.ClusterService/Join" {
			cluster.sawJoinToken = auth
		} else if strings.HasPrefix(r.URL.Path, "/hotbed.v1.ClusterService/") {
			cluster.sawWorkerToken = auth
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cluster.baseURL = ts.URL

	kvmDev := filepath.Join(root, "dev", "kvm")
	if err := os.MkdirAll(filepath.Dir(kvmDev), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kvmDev, nil, 0o660); err != nil {
		t.Fatal(err)
	}

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]*user.User{
		me.Username: me,
	}
	var ran []string

	env := linuxProvisionEnv{
		euid:               func() int { return 0 },
		arch:               goruntime.GOARCH,
		defaultBaseDir:     filepath.Join(root, "var", "lib", "hotbed"),
		unitDir:            filepath.Join(root, "etc", "systemd", "system"),
		setupHostBin:       filepath.Join(root, "usr", "local", "sbin", "hotbed-setup-host"),
		cladefsDir:         filepath.Join(root, "etc", "cladefs"),
		cladefsTOML:        filepath.Join(root, "etc", "cladefs", "cladefs.toml"),
		cladefsEnv:         filepath.Join(root, "etc", "cladefs", "cladefsd.env"),
		masterKeyFile:      filepath.Join(root, "etc", "cladefs", "master-key"),
		machinedImages:     filepath.Join(root, "var", "lib", "machined", "images"),
		machinedSock:       filepath.Join(root, "run", "machined", "machined.sock"),
		installedHotbedBin: hotbedBin,
		defaultGuestdBin:   guestdBin,
		trustRoot:          root,
		expectedUID:        uint32(os.Geteuid()),
		kvmDevPath:         kvmDev,
		defaultDataRoot:    filepath.Join(root, "var", "lib", "cladefsd"),
		lookupUser: func(name string) (*user.User, error) {
			if u, ok := users[name]; ok {
				return u, nil
			}
			return nil, user.UnknownUserError(name)
		},
		lookPath: func(name string) (string, error) {
			return "/usr/bin/" + name, nil
		},
		run: func(_ context.Context, name string, args ...string) (string, error) {
			cmd := name + " " + strings.Join(args, " ")
			ran = append(ran, cmd)
			if name == "useradd" {
				uname := args[len(args)-1]
				users[uname] = &user.User{Username: uname, Uid: "1001", Gid: "1001", HomeDir: filepath.Join(root, "home", uname)}
			}
			if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
				return "active\n", nil
			}
			return "", nil
		},
		runEnv: func(_ context.Context, _ []string, name string, args ...string) (string, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return "", nil
		},
		chown:               func(string, int, int) error { return nil },
		ensureKVM:           func(context.Context, string) error { return nil },
		ensureUserfaultfd:   func(context.Context, string) error { return nil },
		checkGuestAddrSpace: func() error { return nil },
		kernelRelease:       func(context.Context) (string, error) { return "6.14.0-generic", nil },
		waitMachinedSocket:  func(context.Context, string, time.Duration) error { return nil },
		caBundlePaths:       []string{kvmDev},
	}

	fakeCheck := func(_ context.Context, _ worker.JoinOptions) (string, error) {
		return "cladefs", nil
	}

	// Simulate running directly as root (SUDO_USER unset): command user should
	// default to "hotbed" and be auto-created.
	t.Setenv("SUDO_USER", "")
	var progress bytes.Buffer
	res, err := provisionLinux(t.Context(), ProvisionOptions{
		Options: Options{
			Controller: ts.URL,
			Token:      "hbj_join_token",
			User:       me.Username, // must resolve via real os/user.Lookup inside worker.Join
			Progress:   &progress,
		},
	}, ts.Client(), fakeCheck, env)
	if err != nil {
		t.Fatalf("provisionLinux: %v\nprogress:\n%s", err, progress.String())
	}

	if res.HotbedBuild != 505 || res.CladefsdVersion != "cladefs-v9" || res.FirecrackerVersion != "fc-v9" || res.KernelVersion != "cladefs-v9" {
		t.Fatalf("unexpected versions in result: %+v", res)
	}
	if !res.Running || !res.AutoUpgrade {
		t.Fatalf("expected Running=true AutoUpgrade=true, got %+v", res)
	}
	if cluster.sawJoinToken != "Bearer hbj_join_token" {
		t.Fatalf("Join auth = %q, want Bearer hbj_join_token", cluster.sawJoinToken)
	}
	if cluster.sawWorkerToken != "Bearer hbw_node_secret" {
		t.Fatalf("post-Join worker RPC auth = %q, want Bearer hbw_node_secret", cluster.sawWorkerToken)
	}

	// Verify installed binaries match downloaded bytes.
	for path, want := range map[string][]byte{
		hotbedBin:   cluster.hotbedPayload,
		machinedBin: cluster.machinedBytes,
		fcBin:       cluster.fcBytes,
		guestdBin:   cluster.guestdPayload,
	} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s = (%q, %v), want %q", path, got, err, want)
		}
	}

	// Verify /etc/cladefs files were written with bucket URL and data roots.
	tomlBytes, err := os.ReadFile(env.cladefsTOML)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tomlBytes), `url = "s3://hotbed-cells"`) || !strings.Contains(string(tomlBytes), env.defaultDataRoot) {
		t.Fatalf("unexpected cladefs.toml:\n%s", tomlBytes)
	}

	// Verify hotbed.json has VM enabled, ManagedHost, and AutoUpgradeSystem=true.
	cfg, err := statedir.Load(res.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Worker == nil || cfg.Worker.VM == nil || !cfg.Worker.VM.Enabled || !cfg.Worker.VM.Default {
		t.Fatalf("hotbed.json missing enabled VM config: %+v", cfg.Worker)
	}
	if !cfg.Worker.AutoUpgradeSystem || cfg.Worker.ManagedHost == nil {
		t.Fatalf("hotbed.json missing AutoUpgradeSystem or ManagedHost: %+v", cfg.Worker)
	}
	if cfg.Worker.VM.KernelPath == "" {
		t.Fatalf("hotbed.json missing staged KernelPath")
	}

	// Verify systemd units were written and started in order.
	workerSlice, err := os.ReadFile(filepath.Join(env.unitDir, linuxWorkerSlice))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workerSlice), "CPUWeight=1") || !strings.Contains(string(workerSlice), "IOWeight=1") {
		t.Fatalf("unexpected %s:\n%s", linuxWorkerSlice, workerSlice)
	}
	workerUnit, err := os.ReadFile(filepath.Join(env.unitDir, linuxWorkerService))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workerUnit), "ExecStart="+hotbedBin+" serve "+res.StateDir) {
		t.Fatalf("unexpected hotbed-worker.service:\n%s", workerUnit)
	}
	for _, wantCmd := range []string{
		"useradd --system --user-group --no-create-home --shell /usr/sbin/nologin cladefsd",
		"systemctl daemon-reload",
		"systemctl enable machined.service hotbed-worker.service",
		"systemctl restart machined.service",
		"systemctl restart hotbed-worker.service",
	} {
		if !slices.Contains(ran, wantCmd) {
			t.Errorf("missing command %q in ran=%v", wantCmd, ran)
		}
	}

	// Verify idempotent re-run succeeds without error.
	res2, err := provisionLinux(t.Context(), ProvisionOptions{
		Options: Options{
			Controller: ts.URL,
			User:       me.Username,
		},
	}, ts.Client(), fakeCheck, env)
	if err != nil {
		t.Fatalf("second idempotent provisionLinux: %v", err)
	}
	if res2.ClusterID != "cluster-1" || !res2.Running {
		t.Fatalf("second provisionLinux result = %+v", res2)
	}
}

func TestKernelOlderThan(t *testing.T) {
	cases := map[string]bool{
		"6.8.0-45-generic":  true,
		"5.15.0-101":        true,
		"6.9.0":             false,
		"6.12.1-arch1-1":    false,
		"7.0.0-1-generic":   false,
		"not-a-kernel-name": false,
	}
	for rel, want := range cases {
		if got := kernelOlderThan(rel, 6, 9); got != want {
			t.Errorf("kernelOlderThan(%q, 6, 9) = %v, want %v", rel, got, want)
		}
	}
}

func TestResolveProvisionCommandUser(t *testing.T) {
	t.Setenv("SUDO_USER", "alice")
	if got, err := resolveProvisionCommandUser(""); err != nil || got != "alice" {
		t.Fatalf("with SUDO_USER=alice: (%q, %v), want alice", got, err)
	}
	t.Setenv("SUDO_USER", "")
	if got, err := resolveProvisionCommandUser(""); err != nil || got != "hotbed" {
		t.Fatalf("as direct root: (%q, %v), want hotbed", got, err)
	}
	if _, err := resolveProvisionCommandUser("root"); err == nil {
		t.Fatal("explicit --user root succeeded, want error")
	}
}
