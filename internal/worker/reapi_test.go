package worker

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/reapi"
	"github.com/semistrict/hotbed/internal/statedir"
	"github.com/semistrict/hotbed/internal/storage"
)

type memREAPIStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memREAPIStore) Head(_ context.Context, key string) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	return int64(len(b)), ok, nil
}

func (m *memREAPIStore) Get(_ context.Context, key string) (io.ReadCloser, int64, error) {
	m.mu.Lock()
	b, ok := m.objs[key]
	m.mu.Unlock()
	if !ok {
		return nil, 0, reapi.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), b...))), int64(len(b)), nil
}

func (m *memREAPIStore) Put(_ context.Context, key string, body io.ReadSeeker, _ int64) error {
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objs[key] = b
	m.mu.Unlock()
	return nil
}

func (m *memREAPIStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objs, key)
	m.mu.Unlock()
	return nil
}

func TestWorkerREAPIIntegrationAndAdmissionHold(t *testing.T) {
	ctx := context.Background()
	// Use a short /tmp path so reapi/reapi.sock stays under macOS's 104-byte sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "hb-reapi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	objStore := &memREAPIStore{objs: map[string][]byte{}}
	execTrue := true
	// A cloud node puts the REAPI cache on its NVMe, outside the state dir.
	reapiDir := filepath.Join(dir, "nvme-reapi")

	store := storage.NewDir(dir)
	eng, err := NewEngine(ctx, EngineConfig{
		Dir:                 dir,
		NodeID:              "w-reapi-test",
		Host:                "reapi-node",
		Store:               store,
		BaseImage:           fake.BaseImage(store),
		System:              fake.NewSystem(),
		REAPI:               &statedir.REAPIConfig{Enabled: &execTrue, ExecuteEnabled: &execTrue, Dir: &reapiDir},
		REAPIObjectStore:    objStore,
		REAPIDisableSandbox: true,
	})
	if err != nil {
		t.Fatalf("NewEngine with REAPI: %v", err)
	}
	defer eng.Close()
	if want := filepath.Join(reapiDir, "reapi.sock"); eng.reapi.sockPath != want {
		t.Fatalf("REAPI socket at %s, want %s under the configured dir", eng.reapi.sockPath, want)
	}

	// 1. Heartbeat reports REAPI enabled, accepting, with slots.
	hb := eng.Heartbeat("cluster-1")
	if hb.GetReapi() == nil || !hb.GetReapi().GetEnabled() || !hb.GetReapi().GetExecuteEnabled() || !hb.GetReapi().GetAccepting() {
		t.Fatalf("unexpected heartbeat REAPI status: %+v", hb.GetReapi())
	}

	// 2. Guest workspace env includes siso/bazel/RBE variables.
	env := eng.reapiWorkspaceEnv("browsish")
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"HOTBED_REAPI_ADDRESS=127.0.0.1:8980",
		"HOTBED_REAPI_INSTANCE=browsish",
		"SISO_REAPI_ADDRESS=127.0.0.1:8980",
		"SISO_REAPI_INSTANCE=browsish",
		"SISO_REAPI_INSECURE=true",
		"HOTBED_BAZELRC=/run/hotbed/reapi/bazelrc",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("reapiWorkspaceEnv missing %q in:\n%s", want, joined)
		}
	}

	// 3. Stage an Action in CAS and execute via Engine.RunREAPIAction.
	cmdProto := &re.Command{
		Arguments:   []string{"/bin/sh", "-c", "echo worker-reapi-ok > out.txt"},
		OutputPaths: []string{"out.txt"},
	}
	cmdBytes, _ := proto.Marshal(cmdProto)
	cmdDigest, err := eng.reapi.cas.PutBytes(ctx, nil, cmdBytes)
	if err != nil {
		t.Fatal(err)
	}
	actionProto := &re.Action{
		CommandDigest:   cmdDigest,
		InputRootDigest: reapi.EmptyDigest,
	}
	actionBytes, _ := proto.Marshal(actionProto)
	actionDigest, err := eng.reapi.cas.PutBytes(ctx, nil, actionBytes)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := eng.RunREAPIAction(ctx, &pb.RunREAPIActionRequest{
		InstanceName:     "browsish",
		ActionDigestHash: actionDigest.Hash,
		ActionDigestSize: actionDigest.SizeBytes,
	})
	if err != nil {
		t.Fatalf("RunREAPIAction: %v", err)
	}
	if resp.GetGrpcCode() != 0 || resp.GetExitCode() != 0 {
		t.Fatalf("unexpected RunREAPIAction result: code=%d exit=%d msg=%q", resp.GetGrpcCode(), resp.GetExitCode(), resp.GetGrpcMessage())
	}
	var ar re.ActionResult
	if err := proto.Unmarshal(resp.GetActionResultProto(), &ar); err != nil {
		t.Fatalf("unmarshal ActionResult: %v", err)
	}
	if len(ar.OutputFiles) != 1 || ar.OutputFiles[0].Path != "out.txt" {
		t.Fatalf("unexpected outputs: %+v", ar.OutputFiles)
	}

	// 4. Simulate CPU pressure admission hold -> worker refuses new REAPI actions with ResourceExhausted.
	eng.mu.Lock()
	eng.cpu.holding = true
	eng.mu.Unlock()
	if st := eng.Heartbeat("cluster-1").GetReapi(); st.GetAccepting() {
		t.Fatalf("expected heartbeat accepting=false while node is under CPU hold")
	}
	heldResp, err := eng.RunREAPIAction(ctx, &pb.RunREAPIActionRequest{
		InstanceName:     "browsish",
		ActionDigestHash: actionDigest.Hash,
		ActionDigestSize: actionDigest.SizeBytes,
	})
	if err != nil {
		t.Fatalf("RunREAPIAction under hold: %v", err)
	}
	if heldResp.GetGrpcCode() != int32(codes.ResourceExhausted) {
		t.Fatalf("expected ResourceExhausted under CPU hold, got code=%d msg=%q", heldResp.GetGrpcCode(), heldResp.GetGrpcMessage())
	}
}
