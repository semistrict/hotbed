package vm

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestHashFileSHA256CachesByStatAndInvalidatesOnChange(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "hotbed-guestd")
	if err := os.WriteFile(bin, []byte("guestd-v1"), 0o755); err != nil {
		t.Fatal(err)
	}

	var hashes atomic.Int32
	fileSHA256Mu.Lock()
	clear(fileSHA256Cache)
	prevHook := onHashFileSHA256
	onHashFileSHA256 = func(path string) {
		if path == bin {
			hashes.Add(1)
		}
	}
	fileSHA256Mu.Unlock()
	t.Cleanup(func() {
		fileSHA256Mu.Lock()
		onHashFileSHA256 = prevHook
		fileSHA256Mu.Unlock()
	})

	outDir := filepath.Join(dir, "initramfs")
	p1, err := EnsureInitramfs(outDir, bin)
	if err != nil {
		t.Fatalf("first EnsureInitramfs: %v", err)
	}
	if got := hashes.Load(); got != 1 {
		t.Fatalf("hashes after first EnsureInitramfs = %d, want 1", got)
	}

	p2, err := EnsureInitramfs(outDir, bin)
	if err != nil {
		t.Fatalf("second EnsureInitramfs: %v", err)
	}
	if p2 != p1 {
		t.Fatalf("second EnsureInitramfs path = %q, want %q", p2, p1)
	}
	if got := hashes.Load(); got != 1 {
		t.Fatalf("hashes after cached EnsureInitramfs = %d, want 1 (cache hit)", got)
	}

	// Atomically replacing the binary with a different inode/content must
	// invalidate the cache even when the file length is identical.
	tmp := filepath.Join(dir, "hotbed-guestd.new")
	if err := os.WriteFile(tmp, []byte("guestd-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, bin); err != nil {
		t.Fatal(err)
	}
	p3, err := EnsureInitramfs(outDir, bin)
	if err != nil {
		t.Fatalf("EnsureInitramfs after replacement: %v", err)
	}
	if p3 == p1 {
		t.Fatalf("replaced binary reused old initramfs %q", p1)
	}
	if got := hashes.Load(); got != 2 {
		t.Fatalf("hashes after replacement = %d, want 2", got)
	}

	// In-place overwrite with different mtime must also invalidate the cache.
	if err := os.WriteFile(bin, []byte("guestd-v3"), 0o755); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(bin, future, future); err != nil {
		t.Fatal(err)
	}
	p4, err := EnsureInitramfs(outDir, bin)
	if err != nil {
		t.Fatalf("EnsureInitramfs after in-place write: %v", err)
	}
	if p4 == p3 {
		t.Fatalf("in-place updated binary reused old initramfs %q", p3)
	}
	if got := hashes.Load(); got != 3 {
		t.Fatalf("hashes after in-place update = %d, want 3", got)
	}
}

func TestWaitHealthyScheduleWidensProgressively(t *testing.T) {
	t.Parallel()
	cases := []struct {
		elapsed time.Duration
		timeout time.Duration
		poll    time.Duration
	}{
		{0, 150 * time.Millisecond, 20 * time.Millisecond},
		{1499 * time.Millisecond, 150 * time.Millisecond, 20 * time.Millisecond},
		{1500 * time.Millisecond, 300 * time.Millisecond, 30 * time.Millisecond},
		{3 * time.Second, 600 * time.Millisecond, 50 * time.Millisecond},
		{5 * time.Second, 2 * time.Second, 100 * time.Millisecond},
	}
	for _, tc := range cases {
		gotTimeout, gotPoll := waitHealthySchedule(tc.elapsed)
		if gotTimeout != tc.timeout || gotPoll != tc.poll {
			t.Errorf("waitHealthySchedule(%v) = (%v, %v), want (%v, %v)",
				tc.elapsed, gotTimeout, gotPoll, tc.timeout, tc.poll)
		}
	}
}
