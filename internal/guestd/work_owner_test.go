package guestd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
	"github.com/semistrict/hotbed/internal/gitops"
)

// Regression test for board 16212: Shutdown(NormalizeWorkOwner=true) walks
// /work in parallel before syncing filesystems, chowning only root-owned
// entries (including nested directories, files, and symlinks without following
// symlink targets) back to the workspace user.
func TestShutdownNormalizeWorkOwnerChownsRootEntriesBeforeSync(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()

	rootDir := filepath.Join(workDir, "cladefs", "target", "debug", "build", "cladefs_config", "hash", "fingerprint")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootFile := filepath.Join(rootDir, "lib-cladefs_config")
	if err := os.WriteFile(rootFile, []byte("fp"), 0o644); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(workDir, "cladefs", "Cargo.toml")
	if err := os.WriteFile(userFile, []byte("[workspace]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "secret")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootLink := filepath.Join(workDir, "cladefs", "target", "link-outside")
	if err := os.Symlink(outsideFile, rootLink); err != nil {
		t.Fatal(err)
	}

	rootOwned := map[string]bool{
		rootDir:  true,
		rootFile: true,
		rootLink: true,
	}

	passwd := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(passwd, []byte("root:x:0:0:root:/root:/bin/bash\nhotbed:x:1001:1001::/work/.hotbed/home:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []string
	var chownedPaths []string

	srv, err := NewServer(ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.passwdPath = passwd
	srv.workOwnerNeedsChown = func(path string, _ *syscall.Stat_t) bool {
		return rootOwned[path]
	}
	srv.workOwnerChown = func(path string, uid, gid int) error {
		mu.Lock()
		defer mu.Unlock()
		if uid != 1001 || gid != 1001 {
			t.Errorf("lchown(%s) got (%d,%d), want (1001,1001)", path, uid, gid)
		}
		chownedPaths = append(chownedPaths, path)
		events = append(events, "chown:"+filepath.Base(path))
		return nil
	}
	srv.syncFS = func() {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, "syncfs")
	}

	// Normal shutdown without NormalizeWorkOwner must NOT walk/chown /work.
	if _, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{SyncFs: true}); err != nil {
		t.Fatalf("Shutdown(SyncFs=true): %v", err)
	}
	if len(chownedPaths) != 0 {
		t.Fatalf("unexpected chowns without NormalizeWorkOwner: %v", chownedPaths)
	}

	// Capture shutdown with NormalizeWorkOwner=true must chown all root-owned
	// entries (and only those) BEFORE syncFS runs.
	events = nil
	if _, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	}); err != nil {
		t.Fatalf("Shutdown(NormalizeWorkOwner=true): %v", err)
	}
	slices.Sort(chownedPaths)
	want := []string{rootDir, rootFile, rootLink}
	slices.Sort(want)
	if !slices.Equal(chownedPaths, want) {
		t.Fatalf("chowned = %v, want %v", chownedPaths, want)
	}
	if len(events) == 0 || events[len(events)-1] != "syncfs" {
		t.Fatalf("events = %v, want syncfs after all chowns", events)
	}
}

func TestDefaultWorkOwnerNeedsChownMatchesRootUidOrGid(t *testing.T) {
	cases := []struct {
		uid, gid uint32
		want     bool
	}{
		{0, 0, true},
		{0, 1000, true},
		{1000, 0, true},
		{1000, 1000, false},
	}
	for _, tc := range cases {
		got := defaultWorkOwnerNeedsChown("/work/f", &syscall.Stat_t{Uid: tc.uid, Gid: tc.gid})
		if got != tc.want {
			t.Errorf("defaultWorkOwnerNeedsChown(uid=%d, gid=%d) = %v, want %v", tc.uid, tc.gid, got, tc.want)
		}
	}
}

// Regression test for board 16443: when /work ownership normalization fails
// (e.g. lchown error), Shutdown must still flush filesystems (SyncFs) and
// return an error so base capture aborts instead of publishing root-owned files.
func TestShutdownNormalizeWorkOwnerPropagatesLchownErrorAfterSync(t *testing.T) {
	workDir := t.TempDir()
	rootFile := filepath.Join(workDir, "target", "lib-cladefs_config")
	if err := os.MkdirAll(filepath.Dir(rootFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootFile, []byte("fp"), 0o644); err != nil {
		t.Fatal(err)
	}
	passwd := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(passwd, []byte("root:x:0:0:root:/root:/bin/bash\nhotbed:x:1000:1000::/work/.hotbed/home:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.passwdPath = passwd
	srv.workOwnerNeedsChown = func(path string, _ *syscall.Stat_t) bool {
		return path == rootFile
	}
	srv.workOwnerChown = func(string, int, int) error {
		return errors.New("operation not permitted")
	}
	synced := false
	srv.syncFS = func() { synced = true }

	_, err = srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err == nil || !strings.Contains(err.Error(), "normalize /work ownership") {
		t.Fatalf("Shutdown err = %v, want normalize /work ownership error", err)
	}
	if !synced {
		t.Fatal("Shutdown skipped syncFS when ownership normalization failed")
	}
}

// Regression test for board 16942: Shutdown(SyncFs=true, PowerOff=true) must
// quiesce the root filesystem synchronously BEFORE returning ShutdownResponse
// so the XFS flush runs inside the host's 3m SyncShutdownTimeout instead of
// racing the 5s post-RPC ShutdownTimeout and getting SIGKILLed mid-quiesce.
func TestShutdownSyncPowerOffQuiescesBeforeReturning(t *testing.T) {
	quiesced := false
	powerOffCh := make(chan struct{}, 1)
	srv, err := NewServer(ServerConfig{
		WorkDir:       t.TempDir(),
		StateDir:      t.TempDir(),
		RunDir:        t.TempDir(),
		AllowPowerOff: true,
		QuiesceFS: func() func() {
			quiesced = true
			return nil
		},
		PowerOff: func() error {
			powerOffCh <- struct{}{}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.syncFS = func() {}

	if _, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:   true,
		PowerOff: true,
	}); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !quiesced {
		t.Fatal("Shutdown returned before QuiesceFS ran")
	}
	<-powerOffCh
}

// Regression test for #20213: host/in-process test servers (AllowPowerOff=false)
// must never invoke the global syscall.Sync() (syncFilesystemsFn), which flushes
// all dirty pages across the test VM kernel and stalls parallel -race tests.
func TestShutdownSyncFSRequiresAllowPowerOff(t *testing.T) {
	orig := syncFilesystemsFn
	t.Cleanup(func() { syncFilesystemsFn = orig })
	var calls int
	syncFilesystemsFn = func() { calls++ }

	srvDenied, err := NewServer(ServerConfig{
		WorkDir:  t.TempDir(),
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srvDenied.Shutdown(t.Context(), &guestdv1.ShutdownRequest{SyncFs: true}); err != nil {
		t.Fatalf("Shutdown (denied): %v", err)
	}
	if calls != 0 {
		t.Fatalf("syncFilesystemsFn called %d times with AllowPowerOff=false, want 0", calls)
	}

	srvAllowed, err := NewServer(ServerConfig{
		WorkDir:       t.TempDir(),
		StateDir:      t.TempDir(),
		RunDir:        t.TempDir(),
		AllowPowerOff: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srvAllowed.Shutdown(t.Context(), &guestdv1.ShutdownRequest{SyncFs: true}); err != nil {
		t.Fatalf("Shutdown (allowed): %v", err)
	}
	if calls != 1 {
		t.Fatalf("syncFilesystemsFn called %d times with AllowPowerOff=true, want 1", calls)
	}
}

// Regression test: Shutdown(NormalizeWorkOwner=true) must compact multi-pack
// git repos under /work/<repo> BEFORE normalizing ownership and syncing so
// captured warm bases never inherit near-threshold pack counts and newly
// written pack/idx files are chowned back to the workspace user.
func TestShutdownNormalizeWorkOwnerCompactsMultiPackReposBeforeSync(t *testing.T) {
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	countPacks := func(repoDir string) int {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(repoDir, ".git", "objects", "pack"))
		if err != nil {
			t.Fatalf("readdir packs: %v", err)
		}
		n := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".pack") {
				n++
			}
		}
		return n
	}

	workDir := t.TempDir()
	origin := filepath.Join(t.TempDir(), "origin.git")
	runGit("", "init", "--bare", "-q", "-b", "main", origin)

	seed := t.TempDir()
	runGit("", "clone", "-q", origin, seed)
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", ".")
	runGit(seed, "commit", "-q", "-m", "base")
	base := runGit(seed, "rev-parse", "HEAD")
	runGit(seed, "push", "-q", "origin", "main")

	agent := t.TempDir()
	runGit("", "clone", "-q", origin, agent)
	wsRepo := filepath.Join(workDir, "myrepo")
	runGit("", "clone", "-q", origin, wsRepo)

	wsGit := gitops.Git{Dir: wsRepo, Env: []string{
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	}}
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(agent, "a.txt"), []byte(fmt.Sprintf("v%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		snap, err := gitops.Snapshot(t.Context(), agent)
		if err != nil {
			t.Fatalf("iter %d Snapshot: %v", i, err)
		}
		var b bytes.Buffer
		if _, err := gitops.Bundle(t.Context(), snap, base, &b); err != nil {
			t.Fatalf("iter %d Bundle: %v", i, err)
		}
		bundlePath := filepath.Join(t.TempDir(), fmt.Sprintf("sync-%d.bundle", i))
		if err := os.WriteFile(bundlePath, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := gitops.Apply(t.Context(), wsGit, bundlePath, snap.Commit, base, nil); err != nil {
			t.Fatalf("iter %d Apply: %v", i, err)
		}
	}
	packsBefore := countPacks(wsRepo)
	if packsBefore < 3 {
		t.Fatalf("precondition failed: packsBefore = %d, want >= 3", packsBefore)
	}

	passwd := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(passwd, []byte("root:x:0:0:root:/root:/bin/bash\nhotbed:x:1001:1001::/work/.hotbed/home:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(ServerConfig{
		WorkDir:  workDir,
		StateDir: t.TempDir(),
		RunDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.passwdPath = passwd
	var mu sync.Mutex
	var chownedPacks []string
	var packsAtChown int
	var packsAtSync int
	srv.workOwnerNeedsChown = func(path string, _ *syscall.Stat_t) bool {
		return strings.HasSuffix(path, ".pack")
	}
	srv.workOwnerChown = func(path string, _, _ int) error {
		mu.Lock()
		defer mu.Unlock()
		chownedPacks = append(chownedPacks, filepath.Base(path))
		packsAtChown = countPacks(wsRepo)
		return nil
	}
	srv.syncFS = func() {
		mu.Lock()
		defer mu.Unlock()
		packsAtSync = countPacks(wsRepo)
	}

	// Normal shutdown without NormalizeWorkOwner must NOT compact packs or probe repo heads.
	normalResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{SyncFs: true})
	if err != nil {
		t.Fatalf("Shutdown(SyncFs=true): %v", err)
	}
	if len(normalResp.GetRepoHeads()) != 0 {
		t.Fatalf("normal Shutdown returned RepoHeads = %+v, want empty", normalResp.GetRepoHeads())
	}
	if got := countPacks(wsRepo); got != packsBefore {
		t.Fatalf("packs changed without NormalizeWorkOwner: got %d, want %d", got, packsBefore)
	}

	// Capture shutdown with NormalizeWorkOwner=true must compact packs BEFORE
	// ownership normalization sees the pack directory and BEFORE syncFS runs,
	// and report the repo's actual checked-out HEAD (#19823).
	capResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err != nil {
		t.Fatalf("Shutdown(NormalizeWorkOwner=true): %v", err)
	}
	if got := countPacks(wsRepo); got != 1 {
		t.Fatalf("packs after capture Shutdown = %d, want 1", got)
	}
	if len(chownedPacks) != 1 || packsAtChown != 1 {
		t.Fatalf("ownership normalization saw chownedPacks=%v packsAtChown=%d, want 1 compacted pack", chownedPacks, packsAtChown)
	}
	if packsAtSync != 1 {
		t.Fatalf("packsAtSync = %d, want 1", packsAtSync)
	}
	wantHead := strings.TrimSpace(runGit(wsRepo, "rev-parse", "HEAD"))
	wantAnchor := strings.TrimSpace(runGit(wsRepo, "merge-base", "HEAD", "refs/remotes/origin/main"))
	if len(capResp.GetRepoHeads()) != 1 {
		t.Fatalf("capture Shutdown RepoHeads = %+v, want 1 entry", capResp.GetRepoHeads())
	}
	rh := capResp.GetRepoHeads()[0]
	// The 3 synced snapshots above came from uncommitted edits in agent ("hotbed sync"
	// synthetic commit), so probeCaptureRepoHeads must report Dirty=true (#20218).
	if rh.GetRepo() != "myrepo" || rh.GetHead() != wantHead || rh.GetAnchorCommit() != wantAnchor || rh.GetCommitTime() <= 0 || !rh.GetDirty() {
		t.Fatalf("capture Shutdown RepoHead = %+v, want repo=myrepo head=%s anchor=%s commitTime>0 dirty=true", rh, wantHead, wantAnchor)
	}

	// Checking out a clean non-snapshot commit (and a clean "hotbed sync"
	// commit whose tree matches its parent) must report Dirty=false.
	runGit(wsRepo, "checkout", "-q", base)
	cleanResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err != nil {
		t.Fatalf("Shutdown(clean commit): %v", err)
	}
	if len(cleanResp.GetRepoHeads()) != 1 || cleanResp.GetRepoHeads()[0].GetDirty() {
		t.Fatalf("clean commit RepoHeads = %+v, want Dirty=false", cleanResp.GetRepoHeads())
	}

	// Empty "hotbed sync" commit on top of base (clean worktree sync) must report Dirty=false.
	runGit(wsRepo, "commit", "--allow-empty", "-m", "hotbed sync")
	// Gitignored build output must NOT mark the repo dirty.
	if err := os.WriteFile(filepath.Join(wsRepo, ".git", "info", "exclude"), []byte("target/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsRepo, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRepo, "target", "artifact.o"), []byte("obj"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanSyncResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err != nil {
		t.Fatalf("Shutdown(clean hotbed sync commit): %v", err)
	}
	if len(cleanSyncResp.GetRepoHeads()) != 1 || cleanSyncResp.GetRepoHeads()[0].GetDirty() {
		t.Fatalf("clean hotbed sync RepoHeads = %+v, want Dirty=false", cleanSyncResp.GetRepoHeads())
	}

	// Untracked non-ignored file/dir must report Dirty=true so it is never
	// captured into a shared warm base (#20332).
	untrackedDir := filepath.Join(wsRepo, "stray")
	if err := os.MkdirAll(untrackedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(untrackedDir, "leak.rs"), []byte("fn leak() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	untrackedResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err != nil {
		t.Fatalf("Shutdown(untracked file): %v", err)
	}
	if len(untrackedResp.GetRepoHeads()) != 1 || !untrackedResp.GetRepoHeads()[0].GetDirty() {
		t.Fatalf("untracked non-ignored RepoHeads = %+v, want Dirty=true", untrackedResp.GetRepoHeads())
	}
	if err := os.RemoveAll(untrackedDir); err != nil {
		t.Fatal(err)
	}

	// Modifying a tracked file in /work/myrepo must report Dirty=true (#20218).
	if err := os.WriteFile(filepath.Join(wsRepo, "a.txt"), []byte("uncommitted edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyResp, err := srv.Shutdown(t.Context(), &guestdv1.ShutdownRequest{
		SyncFs:             true,
		NormalizeWorkOwner: true,
	})
	if err != nil {
		t.Fatalf("Shutdown(dirty tracked file): %v", err)
	}
	if len(dirtyResp.GetRepoHeads()) != 1 || !dirtyResp.GetRepoHeads()[0].GetDirty() {
		t.Fatalf("dirty tracked file RepoHeads = %+v, want Dirty=true", dirtyResp.GetRepoHeads())
	}
}
