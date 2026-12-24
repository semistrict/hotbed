package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	workerdb "github.com/semistrict/hotbed/internal/worker/db/gen"
)

// Every node's cladefs daemon keeps its cells in the cluster's bucket, with
// the cluster's secrets (the cloud secrets cladefsd-env and
// cladefs-master-key): the controller is their one source. The worker reports
// what its daemon runs with (HeartbeatRequest.cladefs_store), and the
// controller places no work on a node whose daemon runs with other secrets.
// Each heartbeat's reply names the cluster's secrets' digest; a Linux host's
// worker whose cladefsd.service runs with others writes the cluster's over its
// files and restarts it (syncCladefsSecrets). A Mac's machined is hotbed's
// daemon's to configure: it moves machined onto them itself
// (internal/macworker).

// cladefsBucketMeta is the worker database's meta key recording the bucket
// its cladefs backend's cells were in (Engine.cladefsStoreBucket), so a worker
// whose daemon moved to another bucket knows the cells it recorded name
// nothing there, or other nodes' cells.
const cladefsBucketMeta = "cladefs_bucket"

// readCladefsStore is what the node's cladefs daemon runs with, as the files
// keeping its secrets say; nil for a node that runs none. A daemon whose
// secrets the worker cannot read is reported with the error why.
func (e *Engine) readCladefsStore() *pb.CladefsStore {
	b := e.cladefs()
	if b == nil {
		return nil
	}
	files, ok := b.secretsFiles()
	if e.cfg.CladefsSecrets != nil {
		files, ok = *e.cfg.CladefsSecrets, true
	}
	if !ok {
		return &pb.CladefsStore{Bucket: b.StoreBucket(), Error: "hotbed's daemon told the worker its bucket but not where machined's cladefs secrets are (an older daemon): it does as it next starts the worker"}
	}
	s, err := files.Read()
	if err != nil {
		return &pb.CladefsStore{Bucket: b.StoreBucket(), Error: fmt.Sprintf("read the cladefs daemon's secrets: %v", err)}
	}
	st, err := s.Store()
	if err != nil {
		return &pb.CladefsStore{Bucket: b.StoreBucket(), Error: err.Error()}
	}
	if !e.daemonManagedMachined() {
		e.checkCladefsdStarted(st, files)
	}
	return st
}

// checkCladefsdStarted unsets st's digest, as the worker cannot say what a
// host's cladefsd.service runs with, when its secrets files changed since it
// started: systemd read them as it started.
func (e *Engine) checkCladefsdStarted(st *pb.CladefsStore, files cladefsconf.Files) {
	startedAt := cladefsdStartedAt
	if e.cfg.SystemUpgradeOps != nil && e.cfg.SystemUpgradeOps.ServiceStartedAt != nil {
		startedAt = e.cfg.SystemUpgradeOps.ServiceStartedAt
	}
	started, err := startedAt(context.Background(), defaultCladefsdService)
	if err != nil {
		st.Error = fmt.Sprintf("tell when %s started: %v", defaultCladefsdService, err)
		return
	}
	e.mu.Lock()
	if e.serviceStartedAt == nil {
		e.serviceStartedAt = make(map[string]time.Time)
	}
	e.serviceStartedAt[defaultCladefsdService] = started
	e.mu.Unlock()
	for _, path := range []string{files.Env, files.MasterKey} {
		fi, err := os.Stat(path)
		if err != nil {
			st.Error = err.Error()
			return
		}
		// systemd's start time is in whole seconds.
		if fi.ModTime().Truncate(time.Second).After(started) {
			st.SecretsDigest = ""
			st.Error = fmt.Sprintf("%s changed after %s started, which runs with what it said then", path, defaultCladefsdService)
			return
		}
	}
}

// cladefsdStartedAt is when systemd last started service.
func cladefsdStartedAt(ctx context.Context, service string) (time.Time, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--timestamp=unix", "-P", "ActiveEnterTimestamp", service).Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("systemctl show %s: %w", service, err)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(out)), "@")
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil || sec == 0 {
		return time.Time{}, fmt.Errorf("%s is not running (ActiveEnterTimestamp %q)", service, strings.TrimSpace(string(out)))
	}
	return time.Unix(sec, 0), nil
}

// sameSecrets reports whether a and b say the same.
func sameSecrets(a, b cladefsconf.Secrets) bool {
	as, aerr := a.Store()
	bs, berr := b.Store()
	return aerr == nil && berr == nil && as.GetSecretsDigest() == bs.GetSecretsDigest()
}

// cladefsStoreBucket is the bucket the node's cladefs daemon keeps its cells
// in, "" if the worker cannot say.
func (e *Engine) cladefsStoreBucket() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cladefsStore.GetBucket()
}

// daemonManagedMachined reports whether hotbed's own macOS daemon (macworker)
// configures and upgrades machined, rather than a Linux host's systemd-managed
// machined.service.
func (e *Engine) daemonManagedMachined() bool {
	return e.cfg.VM != nil && e.cfg.VM.DaemonManagedMachined()
}

// cladefsStoreMoved reports whether the node's cladefs daemon keeps its cells
// in another bucket than the one this database recorded them in. None
// recorded is another for a Mac's machined, which kept them in a bucket of
// its own before hotbed's daemon gave it the cluster's; for a Linux host's
// machined.service, whose files always named its bucket, it is the one they
// name now, which is recorded. Never when the worker cannot say its bucket.
func (e *Engine) cladefsStoreMoved() (bool, error) {
	bucket := e.cladefsStoreBucket()
	if bucket == "" {
		return false, nil
	}
	was, err := e.db.meta(cladefsBucketMeta)
	if err != nil {
		return false, err
	}
	if was == "" && !e.daemonManagedMachined() {
		return false, e.db.setMeta(cladefsBucketMeta, bucket)
	}
	return was != bucket, nil
}

// leaveCladefsStore forgets the cells the worker recorded in the bucket its
// daemon left: the backend's caches of them (cladefsBackend.forgetStore); the
// workspaces running on one, which fail, as their cell is not there; and the
// bases built in one, which go stale. It never deletes one: its ID may be
// another node's cell in the bucket the daemon is on now. The bucket is
// recorded last, so a worker that stops midway forgets them again.
func (e *Engine) leaveCladefsStore() error {
	bucket := e.cladefsStoreBucket()
	slog.Warn("cladefs daemon keeps its cells in another bucket: forgetting the cells recorded in the one before", "bucket", bucket)
	e.forgetCladefsCells(
		"its cell was in the cladefs bucket this node's daemon left; a new workspace forks the cluster's base",
		"was in the cladefs bucket this node's daemon left",
	)
	return e.db.setMeta(cladefsBucketMeta, bucket)
}

// forgetCladefsCells clears the backend's local cell/base/image caches and
// marks any locally recorded cladefs workspaces failed and bases stale.
func (e *Engine) forgetCladefsCells(wsReason, baseDetailSuffix string) {
	if b := e.cladefs(); b != nil {
		b.forgetStore()
	}
	e.mu.Lock()
	for _, w := range e.workspaces {
		ws := w.ws()
		if ws.GetCladefsCell() == nil {
			continue
		}
		ws.CladefsCell = nil
		if wsHasVolume(w.rec) || ws.State == preparing {
			ws.State = failedWS
			ws.Reason = wsReason
			ws.LastActiveAt = e.nowMs()
		}
		e.saveWorkspace(w, change{what: "failed", detail: ws.Reason})
	}
	staled := false
	for _, base := range e.bases {
		if base.GetCladefsCell() == nil {
			continue
		}
		base.CladefsCell = nil
		if base.State == warm {
			base.State = stale
			staled = true
		}
		e.saveBase(base, change{what: "stale", detail: fmt.Sprintf("base %s %s", base.Id, baseDetailSuffix)})
	}
	e.mu.Unlock()
	if staled {
		e.collectSoon()
	}
}

// cladefsSyncRetry is how long a Linux host's worker waits to try moving its
// cladefsd onto the cluster's secrets again after it failed to.
const cladefsSyncRetry = time.Minute

// cladefsSyncMaxDefer caps how long a Linux host's worker waits for its
// commands and shells to end before it restarts cladefsd onto the cluster's
// secrets, stopping them: the controller gives the node no work meanwhile,
// and a node on another bucket is worth less than the work it would stop.
const cladefsSyncMaxDefer = 10 * time.Minute

// cladefsSecretsFetcher asks the controller for the cluster's cladefs secrets
// (GetCladefsSecrets).
type cladefsSecretsFetcher func(ctx context.Context) (*pb.CladefsSecrets, error)

// syncCladefsSecrets moves a Linux host's cladefsd onto the cluster's
// cladefs secrets when want, their digest from the controller's heartbeat
// reply, is not the digest of the ones it runs with: in the background, once
// its commands and shells end (or cladefsSyncMaxDefer passes), it writes the
// cluster's over the daemon's files, restarts it, and forgets the cells of the
// bucket it left. Nothing for a cluster with none (want ""), a node with no
// cladefs daemon, or a Mac's machined, which hotbed's daemon moves.
func (e *Engine) syncCladefsSecrets(want string, fetch cladefsSecretsFetcher) {
	b := e.cladefs()
	if want == "" || b == nil || e.daemonManagedMachined() {
		return
	}
	files := cladefsconf.DefaultFiles
	if e.cfg.CladefsSecrets != nil {
		files = *e.cfg.CladefsSecrets
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.restarting || e.cladefsStore.GetSecretsDigest() == want || e.cladefsSyncing || e.now().Before(e.cladefsSyncRetryAt) {
		return
	}
	e.cladefsSyncing = true
	e.startBgLocked(func(ctx context.Context) {
		err := e.moveCladefsd(ctx, files, fetch)
		e.mu.Lock()
		e.cladefsSyncing = false
		if err != nil {
			e.cladefsSyncRetryAt = e.now().Add(cladefsSyncRetry)
			e.cladefsStore = clone(e.cladefsStore)
			if e.cladefsStore == nil {
				e.cladefsStore = &pb.CladefsStore{}
			}
			e.cladefsStore.Error = fmt.Sprintf("move cladefsd onto the cluster's cladefs secrets: %v", err)
		}
		e.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			slog.Error("move cladefsd onto the cluster's cladefs secrets", "err", err)
		}
	})
}

// moveCladefsd is syncCladefsSecrets' work.
func (e *Engine) moveCladefsd(ctx context.Context, files cladefsconf.Files, fetch cladefsSecretsFetcher) error {
	secrets, err := fetch(ctx)
	if err != nil {
		return fmt.Errorf("ask the controller for them: %w", api.FromConnect(err))
	}
	next := cladefsconf.Secrets{Env: secrets.GetCladefsdEnv(), MasterKey: []byte(secrets.GetMasterKey())}
	nextStore, err := next.Store()
	if err != nil {
		return fmt.Errorf("the controller's: %w", err)
	}
	// The files first, as systemd reads them only as cladefsd starts: a
	// worker that cannot write them stops no work for it, and one that stops
	// before the restart finds cladefsd started before they changed
	// (readCladefsStore) and restarts it then.
	if cur, err := files.Read(); err != nil || !sameSecrets(cur, next) {
		write := next
		if err == nil {
			write.Env = cladefsconf.Merge(cur.Env, next.Env)
		}
		if err := files.Write(write); err != nil {
			return fmt.Errorf("write them over %s and %s: %w", files.Env, files.MasterKey, err)
		}
	}
	e.waitCladefsdIdle(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	e.mu.Lock()
	was := clone(e.cladefsStore)
	e.mu.Unlock()
	slog.Warn("cladefsd runs with other cladefs secrets than the cluster's: restarting it on the cluster's, written over its files",
		"bucket", was.GetBucket(), "clusterBucket", nextStore.GetBucket(), "env", files.Env, "masterKey", files.MasterKey)
	e.upgradeMu.Lock()
	res := &pb.NodeSystemUpgrade{}
	err = e.drainCladefsd(ctx, res, defaultCladefsdService, drainCladefsdOpts{restart: true}, func() error { return nil })
	e.upgradeMu.Unlock()
	st := e.readCladefsStore()
	e.mu.Lock()
	e.cladefsStore = st
	e.mu.Unlock()
	if err != nil {
		return err
	}
	slog.Info("cladefsd runs with the cluster's cladefs secrets", "bucket", st.GetBucket(),
		"stoppedCommands", res.StoppedCommands, "releasedWorkspaces", res.ReleasedWorkspaces)
	moved, err := e.cladefsStoreMoved()
	if err != nil {
		return fmt.Errorf("read the cladefs bucket recorded: %w", err)
	}
	if moved {
		if err := e.leaveCladefsStore(); err != nil {
			return fmt.Errorf("forget the cells of the cladefs bucket left: %w", err)
		}
	}
	return nil
}

// waitCladefsdIdle waits until no command or shell runs on the node, or
// cladefsSyncMaxDefer passes, or ctx ends.
func (e *Engine) waitCladefsdIdle(ctx context.Context) {
	deadline := e.now().Add(cladefsSyncMaxDefer)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		cmds, shells, _ := e.snapshotActiveUpgradeTargets()
		if len(cmds) == 0 && len(shells) == 0 {
			return
		}
		if !e.now().Before(deadline) {
			slog.Warn("cladefsd moves onto the cluster's cladefs secrets: stopping the work still running", "commands", len(cmds), "shells", len(shells))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// meta is key's value in the database's meta table, "" if it has none.
func (d *db) meta(key string) (string, error) {
	v, err := d.q.GetMeta(context.Background(), key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// setMeta sets key's value in the database's meta table.
func (d *db) setMeta(key, value string) error {
	ctx := context.Background()
	if err := d.q.InsertMetaIgnore(ctx, workerdb.InsertMetaIgnoreParams{Key: key, Value: value}); err != nil {
		return err
	}
	return d.q.UpdateMeta(ctx, workerdb.UpdateMetaParams{Value: value, Key: key})
}
