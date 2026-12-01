package vm

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFCAPIClientMigrationSequence(t *testing.T) {
	sock := filepath.Join(shortSockDir(t), "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var calls []string
	var loadReq fcLoadSnapshotRequest

	mux := http.NewServeMux()
	mux.HandleFunc("/vm", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+body["state"])
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/snapshot/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if body["for_migration"] != true || body["snapshot_type"] != "Full" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"expected for_migration Full snapshot"}`))
			return
		}
		if _, hasMemFile := body["mem_file_path"]; hasMemFile {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"fault_message":"mem_file_path must be omitted for Mappings persist"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tenant":7,"cell":99,"version":3,"ephemeral":false}`))
	})
	mux.HandleFunc("/cladefs/rootfs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+body["state"])
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/snapshot/load", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&loadReq)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	c := newFCAPIClient(sock)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := c.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if err := c.PauseVM(ctx); err != nil {
		t.Fatalf("PauseVM: %v", err)
	}
	mem, err := c.CreateMigrationSnapshot(ctx, "/tmp/vm.state")
	if err != nil {
		t.Fatalf("CreateMigrationSnapshot: %v", err)
	}
	if mem.Tenant != 7 || mem.Cell != 99 || mem.Version != 3 || mem.Ephemeral {
		t.Fatalf("persisted memory = %+v, want tenant=7 cell=99 version=3 ephemeral=false", mem)
	}
	if err := c.ReleaseCladefs(ctx, "rootfs"); err != nil {
		t.Fatalf("ReleaseCladefs: %v", err)
	}
	if err := c.ReopenCladefs(ctx, "rootfs"); err != nil {
		t.Fatalf("ReopenCladefs: %v", err)
	}
	if err := c.ResumeVM(ctx); err != nil {
		t.Fatalf("ResumeVM: %v", err)
	}
	if err := c.LoadSnapshot(ctx, fcLoadSnapshotRequest{
		SnapshotPath: "/tmp/vm.state",
		MemBackend:   fcMemoryBackend{BackendType: "Mappings", BackendPath: "/run/cladefsd/mem.sock"},
		ResumeVM:     true,
		ClockRealtime: true,
		VsockOverride: &fcVsockOverride{UDSPath: "/tmp/vsock.sock"},
		NetworkOverrides: []fcNetworkOverride{{IfaceID: "eth0", HostDevName: "hbt-1234"}},
		CladefsOverrides: []fcCladefsOverride{{
			ID:             "rootfs",
			PathOnHost:     "0000000000007/0000000000010",
			CladefsdSocket: "/run/cladefsd/vm.sock",
			Stream:         &fcCladefsStream{Port: CladefsExtentStreamPort, Listener: "/tmp/vsock.sock_1180172288"},
		}},
	}); err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}

	if loadReq.MemBackend.BackendType != "Mappings" || !loadReq.ClockRealtime || !loadReq.ResumeVM {
		t.Fatalf("loadReq = %+v", loadReq)
	}
	if len(loadReq.CladefsOverrides) != 1 || loadReq.CladefsOverrides[0].Stream == nil || loadReq.CladefsOverrides[0].Stream.Port != CladefsExtentStreamPort {
		t.Fatalf("cladefs overrides = %+v", loadReq.CladefsOverrides)
	}
	want := []string{
		"PATCH /vm Paused",
		"PUT /snapshot/create",
		"PATCH /cladefs/rootfs Released",
		"PATCH /cladefs/rootfs Open",
		"PATCH /vm Resumed",
		"PUT /snapshot/load",
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestFCAPIClientErrorFormatting(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "err.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot/create" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":"memory cell is ephemeral"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"fault_message":"NotFrozen"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	c := newFCAPIClient(sock)
	if err := c.PauseVM(t.Context()); err == nil || !strings.Contains(err.Error(), "NotFrozen") {
		t.Fatalf("PauseVM err = %v, want NotFrozen", err)
	}
	if _, err := c.CreateMigrationSnapshot(t.Context(), "/tmp/s"); err == nil || !strings.Contains(err.Error(), "memory cell is ephemeral") {
		t.Fatalf("CreateMigrationSnapshot err = %v, want memory cell is ephemeral", err)
	}
}
