package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/falsimmount"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestFalsimMountBridgeAndReplay(t *testing.T) {
	input := t.TempDir()
	if err := os.Symlink("tool", filepath.Join(input, "alias")); err != nil {
		t.Fatal(err)
	}
	client := &fakeFalsimControllerClient{}
	var snap *pb.FalsimRootfsSnapshot
	client.commitFunc = func(_ context.Context, req *pb.CommitFalsimRootfsRequest) (*pb.FalsimRootfsSnapshot, error) {
		snap = &pb.FalsimRootfsSnapshot{Id: "fsnap-app", RootRef: "cladefs-snap://fsnap-app", RootHash: req.ManifestSha256, ImageFormat: req.RawImageFormat, SizeBytes: req.SizeBytes, Cell: &pb.CladefsCell{Cell: 9, Version: 1}}
		return snap, nil
	}
	client.planFunc = func(_ context.Context, req *pb.PlanFalsimRootfsRequest) (*pb.PlanFalsimRootfsResponse, error) {
		if req.Project != "proj" || req.RawImageFormat != "mount-tar" {
			t.Fatal(req)
		}
		if snap != nil && req.Name == "mount-"+snap.RootHash {
			return &pb.PlanFalsimRootfsResponse{Snapshot: snap, UpToDate: true}, nil
		}
		return &pb.PlanFalsimRootfsResponse{}, nil
	}
	reader := &fakeFalsimVersionReader{}
	eng := &Engine{cfg: EngineConfig{Dir: t.TempDir(), FalsimClient: client, FalsimVersionReader: reader}}
	bridge := eng.falsimBridgeHandler("proj", "session")
	var buf bytes.Buffer
	if err := os.WriteFile(filepath.Join(input, "tool"), []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := falsimmount.Pack(input, &buf); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/mounts/" + digest, 404}, {"POST", "/mounts", 200}, {"GET", "/mounts/" + digest, 200},
	} {
		w := httptest.NewRecorder()
		bridge.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, bytes.NewReader(buf.Bytes())))
		if w.Code != tc.status || w.Code == 200 && (!strings.Contains(w.Body.String(), digest) || !strings.Contains(w.Body.String(), snap.RootRef)) {
			t.Fatalf("%s: %d %s", tc.method, w.Code, w.Body.String())
		}
	}
	reader.data = append(client.lastCommitReq.TarData, make([]byte, 4096)...)
	res := &pb.ResolvedFalsimRootfs{RootRef: snap.RootRef, RootHash: digest, SizeBytes: snap.SizeBytes, Cell: snap.Cell}
	const spec = `{"nodes":[{"name":"selected","mounts":[{"source":"cladefs-snap://fsnap-app","target":"/app","read_only":true},{"source":"cladefs-snap://fsnap-app/tool","target":"/tool","read_only":false}],"disk_image":"cladefs-snap://fsnap-app/tool","disk_mount":"/data","disk_mib":64},{"name":"other","disk_mib":128}]}`
	prepare := func(e *Engine, s string) ([]byte, map[string]string) {
		t.Helper()
		data, servers, inputs, err := e.prepareFalsimSpecAndNBD(t.Context(), s, []*pb.ResolvedFalsimRootfs{res}, t.TempDir())
		if err != nil || len(servers) != 0 || len(inputs.restore) != 2 {
			t.Fatalf("prepare: %s %v %v", data, inputs, err)
		}
		unitRoot := filepath.Join(serviceInputs, digest+"-fsnap-app")
		if len(inputs.trees) != 1 || inputs.trees[unitRoot] == "" {
			t.Fatalf("expected only the selected tree in service namespace: %v", inputs.trees)
		}
		for p, ref := range inputs.restore {
			if want := digest + strings.TrimPrefix(ref, snap.RootRef); inputs.digests[p] != want {
				t.Fatalf("digest for %s = %s, want %s", p, inputs.digests[p], want)
			}
			if strings.Contains(p, e.cfg.Dir) || p != unitRoot+strings.TrimPrefix(ref, snap.RootRef) {
				t.Fatalf("wrong service path: %s", p)
			}
			p = inputs.trees[unitRoot] + strings.TrimPrefix(p, unitRoot)
			if ref == snap.RootRef {
				p = filepath.Join(p, "alias")
			}
			b, err := os.ReadFile(p)
			if err != nil || string(b) != "old" {
				t.Fatalf("pinned bytes at %s: %s %v", p, b, err)
			}
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0755 {
				t.Fatalf("mode: %v %v", st, err)
			}
		}
		return data, inputs.restore
	}
	data, restore := prepare(eng, spec)
	source, _ := json.Marshal(string(data))
	repro := rewriteReproSnapshotRefs([]byte(`{"seed":18446744073709551615,"spec_source":`+string(source)+`,"spec":`+string(data)+`}`), restore)
	var compact bytes.Buffer
	if err := json.Compact(&compact, repro); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(compact.String(), serviceInputs) || strings.Contains(compact.String(), eng.cfg.Dir) || !strings.Contains(compact.String(), "18446744073709551615") {
		t.Fatal(compact.String())
	}
	var saved struct{ Spec json.RawMessage }
	if err := json.Unmarshal(repro, &saved); err != nil {
		t.Fatal(err)
	}
	var expected any
	if err := json.Unmarshal([]byte(spec), &expected); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(expected)
	compact.Reset()
	if err := json.Compact(&compact, saved.Spec); err != nil || !bytes.Equal(compact.Bytes(), want) {
		t.Fatalf("changed spec: %s", repro)
	}
	// A warm hit does not refetch. A different worker must verify the exact original archive.
	eng.cfg.FalsimVersionReader = nil
	prepare(eng, string(repro))
	remote := &Engine{cfg: EngineConfig{Dir: t.TempDir(), FalsimVersionReader: reader}}
	res.RootHash = strings.Repeat("0", 64)
	if _, _, _, err := remote.prepareFalsimSpecAndNBD(t.Context(), string(repro), []*pb.ResolvedFalsimRootfs{res}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("stale mount: %v", err)
	}
	res.RootHash = digest
	prepare(remote, string(repro))
	for _, bad := range []string{"/etc", "../secret", "cladefs-snap://fsnap-app/../other", "cladefs-snap://fsnap-missing", "cladefs-snap://fsnap-app/alias"} {
		if _, _, _, err := eng.prepareFalsimSpecAndNBD(t.Context(), strings.Replace(spec, snap.RootRef, bad, 1), []*pb.ResolvedFalsimRootfs{res}, t.TempDir()); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestFalsimCLIRollout(t *testing.T) {
	for _, version := range []string{"falsim-dd5cb060", "falsim-v0.9.0", "v0.10.1"} {
		e := &Engine{falsimArt: falsimArtifacts{version: version, bin: "falsim", kernel: "kernel", initrd: "initrd"}}
		_, err := e.resolveFalsimBinaries(t.Context(), nil)
		if (err != nil) != (version == "falsim-dd5cb060") {
			t.Fatalf("%s: %v", version, err)
		}
	}
	for _, kind := range []string{"run", "explore", "replay-repro"} {
		argv, err := buildFalsimArgv(kind, "spec", "{}", falsimArgPaths{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(argv, kind) || slices.Contains(argv, "cluster") {
			t.Fatalf("%s: %v", kind, argv)
		}
	}
}

func TestMountImageBlockAlignment(t *testing.T) {
	for _, size := range []int{1024, 3584, 4096, 4608, 10240} {
		b := make([]byte, size) // empty tar and optional record padding
		name := fmt.Sprintf("%x", sha256.Sum256(b))
		p := filepath.Join(t.TempDir(), "archive")
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := stageMountImage(p, "mount-wrong"); err == nil {
			t.Fatal("accepted wrong digest")
		}
		got, err := stageMountImage(p, "mount-"+name)
		if err != nil || got != name {
			t.Fatalf("stage %d: %s %v", size, got, err)
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) != (size+4095)/4096*4096 || !bytes.Equal(raw[:size], b) {
			t.Errorf("archive of %d bytes produced invalid raw disk of %d bytes: %v", size, len(raw), err)
		}
	}
}

func TestFalsimServiceWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	// cmd.Dir sets the launcher's cwd. The separate service defaults to /.
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(`#!/bin/sh
cwd=0
bind=0
for arg in "$@"; do
  [ "$arg" = "--working-directory=$PWD" ] && cwd=1
  [ "$arg" = "--property=BindReadOnlyPaths=/private/worker/tree:/run/hotbed-falsim-inputs/tree" ] && bind=1
done
[ "$cwd$bind" = "11" ] && exit 0
echo "missing service working directory or read-only bind" >&2
exit 1
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if err := (systemdFalsimRunner{}).Run(t.Context(), FalsimRunSpec{RunDir: dir, Binary: "falsim", MountTrees: map[string]string{serviceInputs + "/tree": "/private/worker/tree"}}); err != nil {
		t.Fatal(err)
	}
}
