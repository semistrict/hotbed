package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// registerFalsimBridge mounts the per-command in-VM Falsim HTTP bridge at
// <HOTBED_PROGRESS_URL>/falsim so workspace VM commands can publish incremental
// CladeFS ext4 rootfs snapshots and dispatch L0 Falsim exploration/runs with
// zero cluster credentials inside the VM.
// Call with e.mu held.
func (e *Engine) registerFalsimBridge(c *command) {
	if e.progress == nil || e.cfg.FalsimClient == nil || !api.Live(c.cmd().State) {
		return
	}
	project := c.rec.Project
	sessionID := c.cmd().GetSessionId()
	e.progress.Mount(c.rec.ProgressToken, "falsim", e.falsimBridgeHandler(project, sessionID))
}

func (e *Engine) falsimURL(c *command) string {
	if e.cfg.FalsimClient == nil {
		return ""
	}
	u := e.progressURL(c)
	if u == "" {
		return ""
	}
	return u + "/falsim"
}

func (e *Engine) falsimBridgeHandler(project, sessionID string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /rootfs/plan", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeRootfsPlan(w, r, project)
	})
	mux.HandleFunc("POST /rootfs/commit", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeRootfsCommit(w, r, project)
	})
	mux.HandleFunc("POST /explore", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeRun(w, r, project, sessionID, "explore")
	})
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeRun(w, r, project, sessionID, "run")
	})
	mux.HandleFunc("GET /runs/{runID}/artifacts/{name}", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeArtifactDownload(w, r)
	})
	return mux
}

type bridgeRootfsEntry struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Symlink string `json:"symlink,omitempty"`
	IsDir   bool   `json:"is_dir,omitempty"`
}

func toProtoRootfsEntries(in []bridgeRootfsEntry) []*pb.FalsimRootfsEntry {
	out := make([]*pb.FalsimRootfsEntry, 0, len(in))
	for _, f := range in {
		out = append(out, &pb.FalsimRootfsEntry{
			Path:    f.Path,
			Sha256:  f.SHA256,
			Mode:    f.Mode,
			Size:    f.Size,
			Symlink: f.Symlink,
			IsDir:   f.IsDir,
		})
	}
	return out
}

func (e *Engine) handleBridgeRootfsPlan(w http.ResponseWriter, r *http.Request, project string) {
	var body struct {
		Name    string              `json:"name"`
		SizeMiB int32               `json:"size_mib"`
		Files   []bridgeRootfsEntry `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&body); err != nil {
		writeBridgeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	resp, err := e.cfg.FalsimClient.PlanFalsimRootfs(r.Context(), &pb.PlanFalsimRootfsRequest{
		Project: project,
		Name:    body.Name,
		SizeMib: body.SizeMiB,
		Files:   toProtoRootfsEntries(body.Files),
	})
	if err != nil {
		writeBridgeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := map[string]any{
		"up_to_date":       resp.GetUpToDate(),
		"base_snapshot_id": resp.GetBaseSnapshotId(),
		"upload_paths":     resp.GetUploadPaths(),
		"delete_paths":     resp.GetDeletePaths(),
		"manifest_sha256":  resp.GetManifestSha256(),
	}
	if snap := resp.GetSnapshot(); snap != nil {
		out["snapshot_id"] = snap.GetId()
		out["root_ref"] = snap.GetRootRef()
		out["root_hash"] = snap.GetRootHash()
	}
	writeBridgeJSON(w, http.StatusOK, out)
}

// handleBridgeRootfsCommit accepts multipart/form-data with:
//   - "meta": JSON {name, size_mib, base_snapshot_id, files, delete_paths, manifest_sha256, raw_image_format}
//   - "tar":  binary tar stream (delta or full) or raw image bytes
//
// Builds the CladeFS ext4 cell locally on this worker (avoiding bouncing large
// tar payloads through the Cloudflare Worker controller) and registers the
// resulting immutable CladeFS cell with the controller.
func (e *Engine) handleBridgeRootfsCommit(w http.ResponseWriter, r *http.Request, project string) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(15 * time.Minute))
	_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Minute))

	mr, err := r.MultipartReader()
	if err != nil {
		writeBridgeErr(w, http.StatusBadRequest, "expected multipart/form-data (parts: meta, tar): "+err.Error())
		return
	}
	var meta struct {
		Name           string              `json:"name"`
		SizeMiB        int32               `json:"size_mib"`
		BaseSnapshotID string              `json:"base_snapshot_id"`
		Files          []bridgeRootfsEntry `json:"files"`
		DeletePaths    []string            `json:"delete_paths"`
		ManifestSHA256 string              `json:"manifest_sha256"`
		RawImageFormat string              `json:"raw_image_format"`
	}
	var hasMeta bool
	var tarBuf bytes.Buffer
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			writeBridgeErr(w, http.StatusBadRequest, "read multipart: "+perr.Error())
			return
		}
		switch part.FormName() {
		case "meta":
			if err := json.NewDecoder(io.LimitReader(part, 16<<20)).Decode(&meta); err != nil {
				_ = part.Close()
				writeBridgeErr(w, http.StatusBadRequest, "invalid meta JSON: "+err.Error())
				return
			}
			hasMeta = true
		case "tar", "image":
			if _, err := io.Copy(&tarBuf, io.LimitReader(part, 2<<30)); err != nil {
				_ = part.Close()
				writeBridgeErr(w, http.StatusBadRequest, "read tar payload: "+err.Error())
				return
			}
		}
		_ = part.Close()
	}
	if !hasMeta {
		writeBridgeErr(w, http.StatusBadRequest, "missing required 'meta' multipart field")
		return
	}

	var baseCell *pb.CladefsCell
	if meta.BaseSnapshotID != "" {
		baseSnap, err := e.cfg.FalsimClient.GetFalsimRootfs(r.Context(), &pb.GetFalsimRootfsRequest{Id: meta.BaseSnapshotID})
		if err != nil {
			writeBridgeErr(w, http.StatusBadGateway, "resolve base snapshot: "+err.Error())
			return
		}
		baseCell = baseSnap.GetCell()
	}

	// Build/update the CladeFS ext4 cell locally on this worker.
	built, err := e.CommitWorkerFalsimRootfs(r.Context(), &pb.WorkerCommitFalsimRootfsRequest{
		Project:        project,
		Name:           meta.Name,
		SizeMib:        meta.SizeMiB,
		BaseSnapshotId: meta.BaseSnapshotID,
		BaseCell:       baseCell,
		DeletePaths:    meta.DeletePaths,
		TarData:        tarBuf.Bytes(),
		RawImageFormat: meta.RawImageFormat,
	})
	if err != nil {
		writeBridgeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Register the immutable CladeFS snapshot in the controller.
	registered, err := e.cfg.FalsimClient.CommitFalsimRootfs(r.Context(), &pb.CommitFalsimRootfsRequest{
		Project:        project,
		Name:           meta.Name,
		SizeMib:        meta.SizeMiB,
		BaseSnapshotId: meta.BaseSnapshotID,
		Files:          toProtoRootfsEntries(meta.Files),
		DeletePaths:    meta.DeletePaths,
		ManifestSha256: meta.ManifestSHA256,
		Cell:           built.GetCell(),
		SizeBytes:      built.GetSizeBytes(),
	})
	if err != nil {
		writeBridgeErr(w, http.StatusBadGateway, "register rootfs snapshot: "+err.Error())
		return
	}
	writeBridgeJSON(w, http.StatusOK, map[string]any{
		"snapshot_id": registered.GetId(),
		"root_ref":    registered.GetRootRef(),
		"root_hash":   registered.GetRootHash(),
		"size_bytes":  registered.GetSizeBytes(),
		"cell":        registered.GetCell(),
	})
}

func (e *Engine) handleBridgeRun(w http.ResponseWriter, r *http.Request, project, sessionID, kind string) {
	// Streaming NDJSON response can last for the full exploration budget (hours).
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(2 * time.Minute))
	_ = rc.SetWriteDeadline(time.Time{})

	var body struct {
		Spec           json.RawMessage `json:"spec"`
		Options        json.RawMessage `json:"options"`
		KnownProbes    []string        `json:"known_probes"`
		Shards         int32           `json:"shards"`
		Arch           string          `json:"arch"`
		Node           string          `json:"node"`
		MemBytes       int64           `json:"mem_bytes"`
		CPUs           int32           `json:"cpus"`
		TimeoutSeconds int32           `json:"timeout_seconds"`
		WantReportHTML bool            `json:"want_report_html"`
		WantRepro      bool            `json:"want_repro"`
		Override       *struct {
			Falsim *pb.ManagedArtifact `json:"falsim"`
			Kernel *pb.ManagedArtifact `json:"kernel"`
			Initrd *pb.ManagedArtifact `json:"initrd"`
		} `json:"override"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&body); err != nil {
		writeBridgeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if len(body.Spec) == 0 {
		writeBridgeErr(w, http.StatusBadRequest, "spec is required")
		return
	}

	var override *pb.FalsimArtifactOverride
	if body.Override != nil {
		override = &pb.FalsimArtifactOverride{
			Falsim: body.Override.Falsim,
			Kernel: body.Override.Kernel,
			Initrd: body.Override.Initrd,
		}
	}

	run, err := e.cfg.FalsimClient.StartFalsimRun(r.Context(), &pb.StartFalsimRunRequest{
		Project:        project,
		SessionId:      sessionID,
		Kind:           kind,
		SpecJson:       string(body.Spec),
		OptionsJson:    string(body.Options),
		KnownProbes:    body.KnownProbes,
		Shards:         body.Shards,
		Arch:           body.Arch,
		Node:           body.Node,
		MemBytes:       body.MemBytes,
		Cpus:           body.CPUs,
		TimeoutSeconds: body.TimeoutSeconds,
		Override:       override,
		WantReportHtml: body.WantReportHTML,
		WantRepro:      body.WantRepro,
	})
	if err != nil {
		writeBridgeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	emit := func(ev map[string]any) {
		b, _ := json.Marshal(ev)
		_, _ = w.Write(append(b, '\n'))
		_ = rc.Flush()
	}

	shardInfos := make([]map[string]any, 0, len(run.GetShards()))
	for _, s := range run.GetShards() {
		shardInfos = append(shardInfos, map[string]any{
			"shard": s.GetShardIndex(),
			"node":  s.GetHostname(),
			"state": s.GetState(),
		})
	}
	emit(map[string]any{
		"type":   "started",
		"run_id": run.GetId(),
		"shards": shardInfos,
	})

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	var lastBranches int64 = -1
	var lastStatus string
	for {
		select {
		case <-r.Context().Done():
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = e.cfg.FalsimClient.CancelFalsimRun(cancelCtx, &pb.CancelFalsimRunRequest{Id: run.GetId()})
			cancel()
			return
		case <-ticker.C:
			cur, err := e.cfg.FalsimClient.GetFalsimRun(r.Context(), &pb.GetFalsimRunRequest{Id: run.GetId()})
			if err != nil {
				continue
			}
			if p := cur.GetProgress(); p != nil && (p.GetBranches() != lastBranches || p.GetStatus() != lastStatus) {
				lastBranches = p.GetBranches()
				lastStatus = p.GetStatus()
				emit(map[string]any{
					"type":             "progress",
					"branches":         p.GetBranches(),
					"passed":           p.GetPassed(),
					"failed":           p.GetFailed(),
					"branches_per_sec": p.GetBranchesPerSec(),
					"features":         p.GetFeatures(),
					"elapsed_ms":       p.GetElapsedMs(),
					"status":           p.GetStatus(),
				})
			}
			switch cur.GetState() {
			case "completed":
				artMap := make(map[string]string, len(cur.GetArtifacts()))
				var reportRaw json.RawMessage
				for _, a := range cur.GetArtifacts() {
					artMap[a.GetName()] = fmt.Sprintf("runs/%s/artifacts/%s", cur.GetId(), a.GetName())
					if a.GetName() == "report.json" && e.cfg.ControllerURL != "" {
						base := strings.TrimRight(e.cfg.ControllerURL, "/") + "/falsim-artifacts/" + cur.GetId()
						if data, derr := e.downloadFalsimArtifact(r.Context(), base, cur.GetArtifactToken(), "report.json"); derr == nil {
							reportRaw = json.RawMessage(data)
						}
					}
				}
				if len(reportRaw) == 0 && cur.GetSummaryJson() != "" {
					reportRaw = json.RawMessage(cur.GetSummaryJson())
				}
				emit(map[string]any{
					"type":      "result",
					"run_id":    cur.GetId(),
					"report":    reportRaw,
					"artifacts": artMap,
				})
				return
			case "failed", "cancelled":
				emit(map[string]any{
					"type":    "error",
					"run_id":  cur.GetId(),
					"code":    cur.GetState(),
					"message": cur.GetError(),
				})
				return
			}
		}
	}
}

func (e *Engine) handleBridgeArtifactDownload(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Minute))

	runID := r.PathValue("runID")
	name := r.PathValue("name")
	if runID == "" || name == "" || strings.Contains(name, "/") || strings.Contains(name, "..") {
		writeBridgeErr(w, http.StatusBadRequest, "invalid runID or artifact name")
		return
	}
	run, err := e.cfg.FalsimClient.GetFalsimRun(r.Context(), &pb.GetFalsimRunRequest{Id: runID})
	if err != nil {
		writeBridgeErr(w, http.StatusNotFound, err.Error())
		return
	}
	base := strings.TrimRight(e.cfg.ControllerURL, "/") + "/falsim-artifacts/" + run.GetId()
	data, err := e.downloadFalsimArtifact(r.Context(), base, run.GetArtifactToken(), name)
	if err != nil {
		writeBridgeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeBridgeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeBridgeErr(w http.ResponseWriter, code int, msg string) {
	writeBridgeJSON(w, code, map[string]any{"ok": false, "error": msg})
}
