package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/falsimmount"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// registerFalsimBridge mounts the per-command in-VM Falsim HTTP bridge at
// <HOTBED_PROGRESS_URL>/falsim so workspace VM commands can publish incremental
// CladeFS ext4 rootfs snapshots and dispatch L0 Falsim exploration/runs with
// zero cluster credentials inside the VM. Guarded by e.guardTransfer so worker
// re-exec waits for in-flight bridge commits/streams to finish cleanly.
// Call with e.mu held.
func (e *Engine) registerFalsimBridge(c *command) {
	if e.progress == nil || e.cfg.FalsimClient == nil || !api.Live(c.cmd().State) {
		return
	}
	project := c.rec.Project
	sessionID := c.cmd().GetSessionId()
	e.progress.Mount(c.rec.ProgressToken, "falsim", e.guardTransfer(e.falsimBridgeHandler(project, sessionID)))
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
	mux.HandleFunc("GET /mounts/{digest}", func(w http.ResponseWriter, r *http.Request) {
		plan, err := falsimmount.Plan(r.Context(), e.cfg.FalsimClient, project, r.PathValue("digest"))
		if err != nil {
			writeBridgeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		if !plan.GetUpToDate() {
			writeBridgeErr(w, http.StatusNotFound, "mount not found")
			return
		}
		writeBridgeMount(w, plan.GetSnapshot())
	})
	mux.HandleFunc("POST /mounts", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(15 * time.Minute))
		_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Minute))
		f, err := os.CreateTemp(e.cfg.Dir, ".mount-upload-*")
		if err != nil {
			writeBridgeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if _, err = io.Copy(f, http.MaxBytesReader(w, r.Body, falsimmount.MaxBytes)); err != nil {
			writeBridgeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		snap, err := falsimmount.Publish(r.Context(), e.cfg.FalsimClient, project, f, func(url, token string, _ int64) error {
			return e.uploadFalsimFileToURL(r.Context(), url, token, "application/x-tar", f.Name())
		})
		if err != nil {
			writeBridgeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeBridgeMount(w, snap)
	})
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
	mux.HandleFunc("POST /replay-repro", func(w http.ResponseWriter, r *http.Request) {
		e.handleBridgeRun(w, r, project, sessionID, "replay-repro")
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
//   - "tar" or "image": binary tar stream (delta or full) or raw image bytes
//
// Streams the payload directly to a bounded temp file on disk (never buffering
// gigabytes in worker memory), rejects oversized (> 2 GiB), duplicate, or
// missing payloads, builds the CladeFS ext4 cell locally, and registers it.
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
		Node           string              `json:"node"`
		Arch           string              `json:"arch"`
	}
	var hasMeta, hasPayload bool
	var stagedPath string
	defer func() {
		if stagedPath != "" {
			_ = os.Remove(stagedPath)
		}
	}()

	stageDir := cmp.Or(e.cfg.Dir, os.TempDir())
	if b := e.cladefs(); b != nil && b.currentStore() != nil {
		stageDir = b.currentStore().PickRoot()
	}

	const maxMetaBytes = 16 << 20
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
			if hasMeta {
				_ = part.Close()
				writeBridgeErr(w, http.StatusBadRequest, "duplicate 'meta' multipart field")
				return
			}
			rawMeta, rerr := io.ReadAll(io.LimitReader(part, maxMetaBytes+1))
			_ = part.Close()
			if rerr != nil {
				writeBridgeErr(w, http.StatusBadRequest, "read meta field: "+rerr.Error())
				return
			}
			if len(rawMeta) > maxMetaBytes {
				writeBridgeErr(w, http.StatusRequestEntityTooLarge, "meta JSON exceeds 16 MiB limit")
				return
			}
			if err := json.Unmarshal(rawMeta, &meta); err != nil {
				writeBridgeErr(w, http.StatusBadRequest, "invalid meta JSON: "+err.Error())
				return
			}
			hasMeta = true
		case "tar", "image":
			if hasPayload {
				_ = part.Close()
				writeBridgeErr(w, http.StatusBadRequest, "duplicate 'tar'/'image' multipart field")
				return
			}
			f, cerr := os.CreateTemp(stageDir, ".falsim-bridge-upload-*")
			if cerr != nil {
				_ = part.Close()
				writeBridgeErr(w, http.StatusInternalServerError, "stage upload file: "+cerr.Error())
				return
			}
			stagedPath = f.Name()
			n, cerr := io.Copy(f, io.LimitReader(part, maxFalsimRootfsPayloadBytes+1))
			closeErr := f.Close()
			_ = part.Close()
			if cerr != nil {
				writeBridgeErr(w, http.StatusBadRequest, "read payload: "+cerr.Error())
				return
			}
			if closeErr != nil {
				writeBridgeErr(w, http.StatusInternalServerError, "close staged upload: "+closeErr.Error())
				return
			}
			if n > maxFalsimRootfsPayloadBytes {
				writeBridgeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("rootfs payload exceeds %d-byte limit", maxFalsimRootfsPayloadBytes))
				return
			}
			hasPayload = true
		default:
			_ = part.Close()
		}
	}
	if !hasMeta {
		writeBridgeErr(w, http.StatusBadRequest, "missing required 'meta' multipart field")
		return
	}
	// Require a payload for raw images, cold builds, or deltas that have no deletes.
	if !hasPayload && (meta.RawImageFormat != "" || meta.BaseSnapshotID == "" || len(meta.DeletePaths) == 0) {
		writeBridgeErr(w, http.StatusBadRequest, "missing required 'tar' or 'image' multipart field")
		return
	}

	tryLocal := e.shouldBuildBridgeRootfsLocally(meta.Node, meta.Arch, meta.RawImageFormat)
	var built *pb.FalsimRootfsSnapshot
	if tryLocal {
		var baseCell *pb.CladefsCell
		if meta.BaseSnapshotID != "" {
			baseSnap, err := e.cfg.FalsimClient.GetFalsimRootfs(r.Context(), &pb.GetFalsimRootfsRequest{Id: meta.BaseSnapshotID})
			if err != nil {
				writeBridgeErr(w, http.StatusConflict, "resolve base snapshot (re-run plan): "+err.Error())
				return
			}
			if baseSnap.GetImageFormat() != "" && baseSnap.GetImageFormat() != "ext4" {
				writeBridgeErr(w, http.StatusConflict, fmt.Sprintf("base snapshot %s format %q is not incremental ext4; re-run plan", meta.BaseSnapshotID, baseSnap.GetImageFormat()))
				return
			}
			wantMiB := meta.SizeMiB
			if wantMiB <= 0 {
				wantMiB = defaultFalsimRootfsMiB
			}
			if baseSnap.GetSizeMib() > 0 && baseSnap.GetSizeMib() != wantMiB {
				writeBridgeErr(w, http.StatusConflict, fmt.Sprintf("base snapshot %s size (%d MiB) differs from requested %d MiB; re-run plan", meta.BaseSnapshotID, baseSnap.GetSizeMib(), wantMiB))
				return
			}
			baseCell = baseSnap.GetCell()
		}

		var err error
		built, err = e.commitWorkerFalsimRootfsFile(r.Context(), &pb.WorkerCommitFalsimRootfsRequest{
			Project:        project,
			Name:           meta.Name,
			SizeMib:        meta.SizeMiB,
			BaseSnapshotId: meta.BaseSnapshotID,
			BaseCell:       baseCell,
			DeletePaths:    meta.DeletePaths,
			RawImageFormat: meta.RawImageFormat,
		}, stagedPath)
		if err != nil {
			if e.cfg.FalsimRootfsBuilder == nil && isBridgeRootfsDelegatableErr(err) {
				built = nil
			} else {
				writeBridgeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
	}

	commitReq := &pb.CommitFalsimRootfsRequest{
		Project:        project,
		Name:           meta.Name,
		SizeMib:        meta.SizeMiB,
		BaseSnapshotId: meta.BaseSnapshotID,
		Files:          toProtoRootfsEntries(meta.Files),
		DeletePaths:    meta.DeletePaths,
		ManifestSha256: meta.ManifestSHA256,
		RawImageFormat: meta.RawImageFormat,
		Arch:           meta.Arch,
		Node:           meta.Node,
	}
	if built != nil {
		commitReq.Cell = built.GetCell()
		commitReq.SizeBytes = built.GetSizeBytes()
	} else {
		// Delegate rootfs build to a falsim-l0 worker with memory headroom via
		// the controller instead of failing on a tight/non-L0 workspace host (#20845).
		tarData, payloadURL, payloadToken, serr := e.stageBridgeRootfsPayloadForController(r.Context(), project, meta.Name, stagedPath)
		if serr != nil {
			writeBridgeErr(w, http.StatusBadGateway, "stage rootfs payload for remote build: "+serr.Error())
			return
		}
		commitReq.TarData = tarData
		commitReq.PayloadUrl = payloadURL
		commitReq.PayloadToken = payloadToken
	}

	// Register (or remotely build + register) the immutable CladeFS snapshot in the controller.
	registered, err := e.cfg.FalsimClient.CommitFalsimRootfs(r.Context(), commitReq)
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

const maxBridgeInlineRootfsTarBytes = 4 << 20

// shouldBuildBridgeRootfsLocally reports whether this worker should build the
// CladeFS rootfs cell locally rather than delegating through the controller to
// a falsim-l0 worker with available memory (#20845).
func (e *Engine) shouldBuildBridgeRootfsLocally(reqNode, reqArch, rawImageFormat string) bool {
	if e.cfg.FalsimRootfsBuilder != nil {
		return true
	}
	if n := strings.TrimSpace(reqNode); n != "" && n != e.cfg.Host && n != e.cfg.NodeID {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := strings.TrimSpace(reqArch); a != "" && e.resources.GetArch() != "" && a != e.resources.GetArch() {
		return false
	}
	if !e.falsimL0ReadyLocked() {
		return false
	}
	if strings.TrimSpace(rawImageFormat) == "" {
		if !e.falsimRootfsIncrReadyLocked() {
			return false
		}
	} else if !e.falsimRootfsReadyLocked() {
		return false
	}
	needMem := int64(rootfsStagingMemReserveBytes)
	if strings.TrimSpace(rawImageFormat) == "" {
		needMem += rootfsHelperMemReserveBytes
	}
	return e.checkFalsimAdmissionLocked(needMem) == nil
}

func isBridgeRootfsDelegatableErr(err error) bool {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case api.CodeConflict, api.CodeWorkerUnreachable, api.CodePlatformNotSupported:
			return true
		}
	}
	return false
}

func (e *Engine) stageBridgeRootfsPayloadForController(ctx context.Context, project, name, stagedPath string) (tarData []byte, payloadURL, payloadToken string, err error) {
	if stagedPath == "" {
		return nil, "", "", nil
	}
	fi, err := os.Stat(stagedPath)
	if err != nil {
		return nil, "", "", err
	}
	if fi.Size() <= maxBridgeInlineRootfsTarBytes {
		raw, rerr := os.ReadFile(stagedPath)
		if rerr != nil {
			return nil, "", "", rerr
		}
		return raw, "", "", nil
	}
	plan, err := e.cfg.FalsimClient.PlanFalsimRootfs(ctx, &pb.PlanFalsimRootfsRequest{
		Project:        project,
		Name:           name,
		RawImageFormat: "stage",
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("mint staging upload URL: %w", err)
	}
	if strings.TrimSpace(plan.GetUploadUrl()) == "" {
		return nil, "", "", fmt.Errorf("controller did not return a staging upload URL for %d-byte rootfs payload", fi.Size())
	}
	if err := e.uploadFalsimFileToURL(ctx, plan.GetUploadUrl(), plan.GetUploadToken(), "application/octet-stream", stagedPath); err != nil {
		return nil, "", "", fmt.Errorf("upload staged rootfs payload: %w", err)
	}
	return nil, plan.GetUploadUrl(), plan.GetUploadToken(), nil
}

// bridgeOverrideArtifact accepts either a ManagedArtifact JSON object OR the
// Rust SDK's string shorthand ("url,sha256" or "version,url,sha256") (#8095).
type bridgeOverrideArtifact struct {
	art *pb.ManagedArtifact
}

func (b *bridgeOverrideArtifact) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		b.art = nil
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			b.art = nil
			return nil
		}
		parts := strings.Split(raw, ",")
		switch len(parts) {
		case 2:
			b.art = &pb.ManagedArtifact{Url: strings.TrimSpace(parts[0]), Sha256: strings.TrimSpace(parts[1])}
		case 3:
			b.art = &pb.ManagedArtifact{Version: strings.TrimSpace(parts[0]), Url: strings.TrimSpace(parts[1]), Sha256: strings.TrimSpace(parts[2])}
		default:
			return fmt.Errorf("string override %q must be URL,SHA256 or VERSION,URL,SHA256", raw)
		}
		return nil
	}
	var obj pb.ManagedArtifact
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	b.art = &obj
	return nil
}

func (e *Engine) handleBridgeRun(w http.ResponseWriter, r *http.Request, project, sessionID, kind string) {
	// Streaming NDJSON response can last for the full exploration budget (hours).
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(2 * time.Minute))
	_ = rc.SetWriteDeadline(time.Time{})

	var body struct {
		Spec           json.RawMessage `json:"spec"`
		Repro          json.RawMessage `json:"repro"`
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
			Falsim bridgeOverrideArtifact `json:"falsim"`
			Kernel bridgeOverrideArtifact `json:"kernel"`
			Initrd bridgeOverrideArtifact `json:"initrd"`
		} `json:"override"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&body); err != nil {
		writeBridgeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	specBytes := body.Spec
	if len(specBytes) == 0 && kind == "replay-repro" {
		specBytes = body.Repro
	}
	if len(specBytes) == 0 {
		writeBridgeErr(w, http.StatusBadRequest, "spec is required")
		return
	}

	var override *pb.FalsimArtifactOverride
	if body.Override != nil && (body.Override.Falsim.art != nil || body.Override.Kernel.art != nil || body.Override.Initrd.art != nil) {
		override = &pb.FalsimArtifactOverride{
			Falsim: body.Override.Falsim.art,
			Kernel: body.Override.Kernel.art,
			Initrd: body.Override.Initrd.art,
		}
	}

	wantReportHTML := body.WantReportHTML
	wantRepro := body.WantRepro
	if len(body.Options) > 0 {
		var optFlags struct {
			WantReportHTML bool `json:"want_report_html"`
			WantRepro      bool `json:"want_repro"`
		}
		if json.Unmarshal(body.Options, &optFlags) == nil {
			wantReportHTML = wantReportHTML || optFlags.WantReportHTML
			wantRepro = wantRepro || optFlags.WantRepro
		}
	}

	run, err := e.cfg.FalsimClient.StartFalsimRun(r.Context(), &pb.StartFalsimRunRequest{
		Project:        project,
		SessionId:      sessionID,
		Kind:           kind,
		SpecJson:       string(specBytes),
		OptionsJson:    string(body.Options),
		KnownProbes:    body.KnownProbes,
		Shards:         body.Shards,
		Arch:           body.Arch,
		Node:           body.Node,
		MemBytes:       body.MemBytes,
		Cpus:           body.CPUs,
		TimeoutSeconds: body.TimeoutSeconds,
		Override:       override,
		WantReportHtml: wantReportHTML,
		WantRepro:      wantRepro,
	})
	if err != nil {
		writeBridgeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	emit := func(ev map[string]any) {
		b, merr := json.Marshal(ev)
		if merr != nil {
			b, _ = json.Marshal(map[string]any{
				"type":    "error",
				"run_id":  run.GetId(),
				"code":    "marshal_error",
				"message": "failed to encode bridge event: " + merr.Error(),
			})
		}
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
				hasReportArtifact := false
				addArt := func(name string) {
					rel := fmt.Sprintf("runs/%s/artifacts/%s", cur.GetId(), name)
					if _, exists := artMap[name]; !exists {
						artMap[name] = rel
					}
					// Expose normalized SDK keys alongside exact filenames (e.g. report_html, repro_json).
					switch name {
					case "report.json":
						artMap["report_json"] = rel
					case "report.html":
						artMap["report_html"] = rel
					case "repro.json":
						artMap["repro_json"] = rel
					case "recordings.tar.zst":
						artMap["recordings"] = rel
					}
				}
				for _, a := range cur.GetArtifacts() {
					addArt(a.GetName())
					if a.GetName() == "report.json" {
						hasReportArtifact = true
					}
				}
				for _, s := range cur.GetShards() {
					for _, a := range s.GetArtifacts() {
						addArt(a.GetName())
					}
				}
				var reportRaw json.RawMessage
				if hasReportArtifact {
					if e.cfg.ControllerURL == "" {
						emit(map[string]any{
							"type":      "error",
							"run_id":    cur.GetId(),
							"code":      "report_unavailable",
							"message":   "worker has no controller URL configured to download full report.json",
							"artifacts": artMap,
						})
						return
					}
					base := strings.TrimRight(e.cfg.ControllerURL, "/") + "/falsim-artifacts/" + cur.GetId()
					data, derr := e.downloadFalsimArtifact(r.Context(), base, cur.GetArtifactToken(), "report.json")
					if derr != nil {
						emit(map[string]any{
							"type":      "error",
							"run_id":    cur.GetId(),
							"code":      "report_download_failed",
							"message":   "download full report.json failed: " + derr.Error(),
							"artifacts": artMap,
						})
						return
					}
					if !json.Valid(data) {
						emit(map[string]any{
							"type":      "error",
							"run_id":    cur.GetId(),
							"code":      "report_invalid_json",
							"message":   "downloaded report.json is not valid JSON",
							"artifacts": artMap,
						})
						return
					}
					reportRaw = json.RawMessage(data)
				} else {
					emit(map[string]any{
						"type":      "error",
						"run_id":    cur.GetId(),
						"code":      "report_missing",
						"message":   "completed falsim run produced no report.json artifact",
						"artifacts": artMap,
					})
					return
				}
				ev := map[string]any{
					"type":      "result",
					"run_id":    cur.GetId(),
					"report":    reportRaw,
					"artifacts": artMap,
				}
				if s := cur.GetSummaryJson(); s != "" && json.Valid([]byte(s)) {
					ev["summary"] = json.RawMessage(s)
				}
				emit(ev)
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

func writeBridgeMount(w http.ResponseWriter, s *pb.FalsimRootfsSnapshot) {
	writeBridgeJSON(w, http.StatusOK, map[string]any{"root_ref": s.GetRootRef(), "root_hash": s.GetRootHash(), "snapshot_id": s.GetId()})
}
