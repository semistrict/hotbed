package nbd

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

type fakeVersionReader struct {
	data  []byte
	calls atomic.Int64
}

func (f *fakeVersionReader) ReadVersion(_ context.Context, _, _, _, offset uint64, length uint32) ([]byte, uint64, error) {
	f.calls.Add(1)
	capBytes := uint64(len(f.data))
	if length == 0 {
		return nil, capBytes, nil
	}
	if offset >= capBytes {
		return nil, capBytes, nil
	}
	end := min(offset+uint64(length), capBytes)
	out := make([]byte, end-offset)
	copy(out, f.data[offset:end])
	return out, capBytes, nil
}

func TestServerReadOnlyAndCache(t *testing.T) {
	t.Parallel()
	img := make([]byte, 256<<10+123) // non-chunk-aligned size
	if _, err := rand.Read(img); err != nil {
		t.Fatal(err)
	}
	vr := &fakeVersionReader{data: img}
	raw, err := OpenCladefsReader(t.Context(), vr, 0, 42, 7)
	if err != nil {
		t.Fatalf("OpenCladefsReader: %v", err)
	}
	if vr.calls.Load() != 1 {
		t.Fatalf("expected 1 probe call, got %d", vr.calls.Load())
	}
	cached := NewCachedReader(raw, 64<<10, 1<<20)

	srv, err := NewServer(Export{Name: "rootfs", Reader: cached})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	// Use a short socket path inside /tmp to avoid Unix sun_path limits.
	sockDir, err := os.MkdirTemp("/tmp", "hb-nbd-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "root.nbd")
	if err := srv.ListenUnix(sock, -1, -1, 0o600); err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	// Concurrent clients reading overlapping ranges verify singleflight + cache.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			export := ""
			if worker%2 == 1 {
				export = "rootfs"
			}
			c, err := DialUnix(t.Context(), sock, export)
			if err != nil {
				t.Errorf("worker %d DialUnix: %v", worker, err)
				return
			}
			defer c.Close()
			if c.Size() != int64(len(img)) {
				t.Errorf("worker %d size = %d, want %d", worker, c.Size(), len(img))
			}
			if !c.ReadOnly() {
				t.Errorf("worker %d expected ReadOnly=true", worker)
			}
			// Read across chunk boundaries + tail.
			for _, span := range [][2]int{{0, 4096}, {60000, 12000}, {len(img) - 500, 500}} {
				buf := make([]byte, span[1])
				if _, err := c.ReadAt(buf, int64(span[0])); err != nil {
					t.Errorf("worker %d ReadAt(%d, %d): %v", worker, span[0], span[1], err)
					return
				}
				if !bytes.Equal(buf, img[span[0]:span[0]+span[1]]) {
					t.Errorf("worker %d mismatch at %d..%d", worker, span[0], span[0]+span[1])
					return
				}
			}
			// Write must be refused with NBD_EPERM and stream must remain usable.
			errno, err := c.WriteAt([]byte("nope"), 0)
			if err != nil {
				t.Errorf("worker %d WriteAt transport err: %v", worker, err)
				return
			}
			if errno != errPerm {
				t.Errorf("worker %d WriteAt errno = %d, want %d (EPERM)", worker, errno, errPerm)
			}
			// Out-of-bounds read must fail cleanly without dropping connection.
			bad := make([]byte, 16)
			if _, err := c.ReadAt(bad, int64(len(img))-4); err == nil {
				t.Errorf("worker %d expected out-of-bounds read error", worker)
			}
			// Stream still works after rejected write and invalid read.
			check := make([]byte, 64)
			if _, err := c.ReadAt(check, 1024); err != nil {
				t.Errorf("worker %d post-error ReadAt: %v", worker, err)
			} else if !bytes.Equal(check, img[1024:1088]) {
				t.Errorf("worker %d post-error data mismatch", worker)
			}
		}(i)
	}
	wg.Wait()

	// 1 probe + at most 4 chunks touched (chunks 0, 1, 4 — chunk 2 & 3 untouched!).
	if got := vr.calls.Load(); got > 5 {
		t.Fatalf("expected <= 5 ReadVersion calls with caching, got %d", got)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket %s to be unlinked on Close", sock)
	}
}

func TestFileReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "img.raw")
	want := bytes.Repeat([]byte("cladefs-falsim"), 500)
	if err := os.WriteFile(p, want, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenFileReader(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Size() != int64(len(want)) {
		t.Fatalf("size = %d, want %d", r.Size(), len(want))
	}
	got := make([]byte, 100)
	n, err := r.ReadAt(t.Context(), got, 77)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != 100 || !bytes.Equal(got, want[77:177]) {
		t.Fatalf("FileReader mismatch")
	}
}

func TestSharedCacheCrossRunSharingAndEviction(t *testing.T) {
	t.Parallel()
	imgA := make([]byte, 128<<10)
	imgB := make([]byte, 128<<10)
	_, _ = rand.Read(imgA)
	_, _ = rand.Read(imgB)

	vrA := &fakeVersionReader{data: imgA}
	vrB := &fakeVersionReader{data: imgB}
	rawA1, err := OpenCladefsReader(t.Context(), vrA, 0, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	rawA2, err := OpenCladefsReader(t.Context(), vrA, 0, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := OpenCladefsReader(t.Context(), vrB, 0, 2, 1)
	if err != nil {
		t.Fatal(err)
	}

	// 64 KiB chunks, 128 KiB total budget (fits 2 chunks across all scopes).
	sc := NewSharedCache(64<<10, 128<<10)
	rA1 := sc.Reader("0/1@1", rawA1)
	rA2 := sc.Reader("0/1@1", rawA2)
	rB := sc.Reader("0/2@1", rawB)

	buf := make([]byte, 4096)
	if _, err := rA1.ReadAt(t.Context(), buf, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, imgA[:4096]) {
		t.Fatal("imgA read mismatch")
	}
	callsAfterFirst := vrA.calls.Load()

	// Second independent reader for the same immutable scope hits shared cache (0 new reads!).
	if _, err := rA2.ReadAt(t.Context(), buf, 1024); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, imgA[1024:1024+4096]) {
		t.Fatal("imgA shared-cache read mismatch")
	}
	if vrA.calls.Load() != callsAfterFirst {
		t.Fatalf("expected 0 extra backend reads on shared cache hit, got %d -> %d", callsAfterFirst, vrA.calls.Load())
	}

	// Different scope is isolated and global byte budget is enforced.
	if _, err := rB.ReadAt(t.Context(), buf, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, imgB[:4096]) {
		t.Fatal("imgB read mismatch")
	}
	if _, err := rB.ReadAt(t.Context(), buf, 64<<10); err != nil {
		t.Fatal(err)
	}
	if sc.LenBytes() > 128<<10 {
		t.Fatalf("shared cache exceeded cap: %d > %d", sc.LenBytes(), 128<<10)
	}
	sc.Purge()
	if sc.LenBytes() != 0 {
		t.Fatalf("expected 0 bytes after Purge, got %d", sc.LenBytes())
	}

	// #8235: NewSharedCache must never raise maxBytes above caller's requested cap.
	small := NewSharedCache(256<<10, 64<<10)
	rSmall := small.Reader("0/1@1", rawA1)
	if _, err := rSmall.ReadAt(t.Context(), buf, 0); err != nil {
		t.Fatal(err)
	}
	if small.LenBytes() > 64<<10 {
		t.Fatalf("small cache exceeded requested cap 64 KiB: got %d", small.LenBytes())
	}
}

type blockingReader struct {
	size      int64
	started   chan struct{}
	release   chan struct{}
	canceled  chan struct{}
	data      []byte
	startOnce sync.Once
	cancOnce  sync.Once
}

func (b *blockingReader) Size() int64 { return b.size }

func (b *blockingReader) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	b.startOnce.Do(func() { close(b.started) })
	select {
	case <-b.release:
		n := copy(p, b.data[off:])
		return n, nil
	case <-ctx.Done():
		b.cancOnce.Do(func() { close(b.canceled) })
		return 0, ctx.Err()
	}
}

// #8234: cancelling one sibling waiter preserves the shared fetch for the
// other waiter; cancelling the last waiter cancels the backend promptly; and
// Close() cancels and joins any in-flight fetches.
func TestSharedCacheSiblingIsolationAndCloseJoin(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("A"), 64<<10)

	// Case 1: two waiters; cancel waiter 1, release backend -> waiter 2 succeeds.
	br1 := &blockingReader{
		size:     int64(len(data)),
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		canceled: make(chan struct{}),
		data:     data,
	}
	sc1 := NewSharedCache(64<<10, 128<<10)
	r1 := sc1.Reader("s1", br1)

	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh1 := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := r1.ReadAt(ctx1, buf, 0)
		errCh1 <- err
	}()
	<-br1.started

	errCh2 := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := r1.ReadAt(t.Context(), buf, 0)
		errCh2 <- err
	}()
	// Wait until second waiter joins inflight.
	for {
		sc1.mu.Lock()
		fl := sc1.inflight[chunkKey{scope: "s1", chunkIdx: 0}]
		w := 0
		if fl != nil {
			w = fl.waiters
		}
		sc1.mu.Unlock()
		if w == 2 {
			break
		}
	}
	cancel1()
	if err := <-errCh1; err != context.Canceled {
		t.Fatalf("expected waiter 1 canceled, got %v", err)
	}
	close(br1.release)
	if err := <-errCh2; err != nil {
		t.Fatalf("expected waiter 2 to succeed despite waiter 1 cancel, got %v", err)
	}
	sc1.Close()

	// Case 2: single waiter cancels -> backend ctx is cancelled immediately, Close joins.
	br2 := &blockingReader{
		size:     int64(len(data)),
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		canceled: make(chan struct{}),
		data:     data,
	}
	sc2 := NewSharedCache(64<<10, 128<<10)
	r2 := sc2.Reader("s2", br2)
	ctx2, cancel2 := context.WithCancel(t.Context())
	done2 := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := r2.ReadAt(ctx2, buf, 0)
		done2 <- err
	}()
	<-br2.started
	cancel2()
	if err := <-done2; err != context.Canceled {
		t.Fatalf("expected canceled, got %v", err)
	}
	<-br2.canceled
	sc2.Close()
}
