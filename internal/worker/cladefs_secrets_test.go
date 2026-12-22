package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	oldCladefsEnv     = "CLADEFSD_BUCKET=s3://old\nCLADEFSD_TOKEN=7\nAWS_ENDPOINT=https://old.r2.example\nCLADEFSD_DRAIN=60\n"
	clusterCladefsEnv = "CLADEFSD_BUCKET=s3://cells\nCLADEFSD_TOKEN=7\nAWS_ENDPOINT=https://acct.r2.example\nAWS_SECRET_ACCESS_KEY=secret"
)

// hostCladefsd is a Linux host's cladefsd.service, as a worker's test sees
// it: the files its secrets are kept in, when systemd last started it, and
// its restarts.
type hostCladefsd struct {
	files cladefsconf.Files

	mu       sync.Mutex
	started  time.Time
	restarts int
}

func newHostCladefsd(t *testing.T, env, key string) *hostCladefsd {
	t.Helper()
	dir := t.TempDir()
	h := &hostCladefsd{files: cladefsconf.Files{Env: filepath.Join(dir, "cladefsd.env"), MasterKey: filepath.Join(dir, "master-key")}}
	if err := os.WriteFile(h.files.Env, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.files.MasterKey, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	h.started = time.Now().Add(time.Second)
	return h
}

func (h *hostCladefsd) ops() *SystemUpgradeOps {
	return &SystemUpgradeOps{
		RestartService: func(ctx context.Context, service string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if service != defaultCladefsdService {
				return errors.New("restarted " + service)
			}
			h.restarts++
			h.started = time.Now().Add(time.Second)
			return nil
		},
		Reconnect: func(ctx context.Context) (uint64, error) { return 2, nil },
		ServiceStartedAt: func(ctx context.Context, service string) (time.Time, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.started, nil
		},
	}
}

func (h *hostCladefsd) restarted() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.restarts
}

func storeOf(t *testing.T, env, key string) *pb.CladefsStore {
	t.Helper()
	st, err := (cladefsconf.Secrets{Env: env, MasterKey: []byte(key)}).Store()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// openLinuxEngine is a Firecracker node's worker whose host's cladefsd is h.
func openLinuxEngine(t *testing.T, dir string, h *hostCladefsd) *Engine {
	t.Helper()
	vmb, _ := newTestVMBackend(t, newStrictVMCladefsClient(), newFakeVMLauncher())
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "ubu1-node", Host: "ubu1",
		Store: &fake.Store{Root: filepath.Join(dir, "volumes")}, Units: &fake.Units{}, System: fake.NewSystem(),
		VM: vmb, Runtime: vmb.Runtime(), CladefsSecrets: &h.files, SystemUpgradeOps: h.ops(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func reportedStore(eng *Engine) *pb.CladefsStore { return eng.Heartbeat("c").GetCladefsStore() }

// awaitStore waits for the store eng reports to satisfy ok.
func awaitStore(t *testing.T, eng *Engine, ok func(*pb.CladefsStore) bool, what string) *pb.CladefsStore {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		st := reportedStore(eng)
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker reports %v, not %s", st, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A Linux host's worker reports the bucket and secrets its cladefsd runs
// with, from the files cladefsd.service reads; its first record of the
// bucket forgets nothing (a host's cladefsd was always on the bucket its files
// name). Told the cluster's secrets are others, it writes the cluster's over
// the files, restarts cladefsd, reports the cluster's, and forgets the cells
// it recorded in the bucket it left, deleting none.
func TestLinuxWorkerMovesCladefsdOntoTheClustersSecrets(t *testing.T) {
	t.Parallel()
	h := newHostCladefsd(t, oldCladefsEnv, "old-key")
	dir := t.TempDir()
	// A worker built before it read them recorded no bucket.
	hidden := h.files.Env + ".hidden"
	if err := os.Rename(h.files.Env, hidden); err != nil {
		t.Fatal(err)
	}
	eng := openLinuxEngine(t, dir, h)
	if got := reportedStore(eng); got.GetBucket() != "" || got.GetError() == "" {
		t.Fatalf("reported store without its files = %v, want no bucket and why", got)
	}
	eng.mu.Lock()
	base := &pb.Base{Id: "proj-vm-1", Project: "proj", State: warm, CladefsCell: &pb.CladefsCell{Cell: 5, Version: 2}}
	eng.bases[base.Id] = base
	eng.saveBase(base, change{what: "warm"})
	eng.mu.Unlock()
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Rename(hidden, h.files.Env); err != nil {
		t.Fatal(err)
	}
	eng = openLinuxEngine(t, dir, h)
	defer eng.Close()
	if got, want := reportedStore(eng), storeOf(t, oldCladefsEnv, "old-key"); got.GetBucket() != "s3://old" || got.GetEndpoint() != "https://old.r2.example" ||
		got.GetSecretsDigest() != want.GetSecretsDigest() || got.GetError() != "" {
		t.Fatalf("reported store = %v, want %v", got, want)
	}
	if b, err := eng.db.meta(cladefsBucketMeta); err != nil || b != "s3://old" {
		t.Fatalf("recorded bucket = %q (%v), want s3://old", b, err)
	}
	if got := eng.bases[base.Id]; got.State != warm || got.GetCladefsCell() == nil {
		t.Fatalf("base after the first record of its bucket = %v, want warm on its cell", got)
	}

	cluster := storeOf(t, clusterCladefsEnv, "cluster-key")
	var asked int
	fetch := func(context.Context) (*pb.CladefsSecrets, error) {
		asked++
		return &pb.CladefsSecrets{CladefsdEnv: clusterCladefsEnv, MasterKey: "cluster-key"}, nil
	}
	eng.syncCladefsSecrets(cluster.GetSecretsDigest(), fetch)
	got := awaitStore(t, eng, func(st *pb.CladefsStore) bool { return st.GetSecretsDigest() == cluster.GetSecretsDigest() }, "the cluster's secrets")
	if got.GetBucket() != "s3://cells" || got.GetEndpoint() != "https://acct.r2.example" || got.GetError() != "" {
		t.Fatalf("reported store after the move = %v", got)
	}
	if n := h.restarted(); n != 1 {
		t.Fatalf("cladefsd restarted %d times, want once", n)
	}
	sec, err := h.files.Read()
	if err != nil {
		t.Fatal(err)
	}
	// The host's own setting stays.
	if want := clusterCladefsEnv + "\n# this host's own, kept by its hotbed worker\nCLADEFSD_DRAIN=60\n"; sec.Env != want || string(sec.MasterKey) != "cluster-key" {
		t.Fatalf("cladefsd's files = %q, %q, want %q and the cluster's master key", sec.Env, sec.MasterKey, want)
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		b, err := eng.db.meta(cladefsBucketMeta)
		if err != nil {
			t.Fatal(err)
		}
		if b == "s3://cells" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorded bucket = %q, want s3://cells", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	eng.mu.Lock()
	b := clone(eng.bases[base.Id])
	eng.mu.Unlock()
	if b.State != stale || b.GetCladefsCell() != nil {
		t.Fatalf("base of the bucket left = %v, want stale, no cell", b)
	}

	// On the cluster's secrets, it does nothing more.
	eng.syncCladefsSecrets(cluster.GetSecretsDigest(), fetch)
	if asked != 1 || h.restarted() != 1 {
		t.Fatalf("on the cluster's secrets, it asked %d times and restarted %d", asked, h.restarted())
	}
}

// A worker that cannot get the cluster's secrets stops nothing and restarts
// nothing: it reports why, and asks again a while later, not each heartbeat.
func TestLinuxWorkerReportsWhyItCannotMoveCladefsd(t *testing.T) {
	t.Parallel()
	h := newHostCladefsd(t, oldCladefsEnv, "old-key")
	eng := openLinuxEngine(t, t.TempDir(), h)
	defer eng.Close()
	var asked int
	fetch := func(context.Context) (*pb.CladefsSecrets, error) {
		asked++
		return nil, api.ToConnect(api.Errorf(api.CodeNotJoined, "ubu1 is not a node of this cluster"))
	}
	eng.syncCladefsSecrets("cafe", fetch)
	got := awaitStore(t, eng, func(st *pb.CladefsStore) bool { return st.GetError() != "" }, "an error")
	if want := "move cladefsd onto the cluster's cladefs secrets: ask the controller for them: NOT_JOINED: ubu1 is not a node of this cluster"; got.GetError() != want || got.GetBucket() != "s3://old" {
		t.Fatalf("reported store = %v, want s3://old with the error %q", got, want)
	}
	eng.syncCladefsSecrets("cafe", fetch)
	if asked != 1 || h.restarted() != 0 {
		t.Fatalf("asked %d times, restarted %d, want once, none", asked, h.restarted())
	}
	if sec, err := h.files.Read(); err != nil || sec.Env != oldCladefsEnv {
		t.Fatalf("cladefsd's files = %q (%v), want them untouched", sec.Env, err)
	}
}

// A host's cladefsd runs with what its files said as it started: once they
// change after, the worker cannot say what it runs with, so it reports no
// digest (the controller's then differs, and the worker restarts it).
func TestLinuxWorkerReportsNoDigestForFilesChangedSinceCladefsdStarted(t *testing.T) {
	t.Parallel()
	h := newHostCladefsd(t, oldCladefsEnv, "old-key")
	h.started = time.Now().Add(-time.Hour)
	eng := openLinuxEngine(t, t.TempDir(), h)
	defer eng.Close()
	got := reportedStore(eng)
	if want := h.files.Env + " changed after " + defaultCladefsdService + " started, which runs with what it said then"; got.GetSecretsDigest() != "" || got.GetError() != want || got.GetBucket() != "s3://old" {
		t.Fatalf("reported store = %v, want s3://old with no digest and the error %q", got, want)
	}
}
