package guestd

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	guestdv1 "github.com/semistrict/hotbed/internal/gen/guestd/v1"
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
