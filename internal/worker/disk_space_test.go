package worker

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/semistrict/hotbed/internal/fake"
	"github.com/semistrict/hotbed/internal/storage"
)

// spaceStore is a fake store whose disk's free space a test sets.
type spaceStore struct {
	*fake.Store
	free atomic.Int64
}

func (s *spaceStore) Space(context.Context) (storage.Space, error) {
	return storage.Space{Size: 100 << 30, Free: s.free.Load()}, nil
}

// The disk's free space a node reports, and holds work on, is the
// filesystem's now, as df says it, each sample: not the one the last volume
// walk read, minutes old (issue 43: freed space showed, and held work, two
// minutes on).
func TestReportedDiskFreeIsTheFilesystemsNow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := &spaceStore{Store: &fake.Store{Root: filepath.Join(dir, "volumes")}}
	st.free.Store(1 << 30)
	eng, err := NewEngine(t.Context(), EngineConfig{
		Dir: dir, NodeID: "n1", Host: "mac", Store: st, BaseImage: fake.BaseImage(st.Store), Units: &fake.Units{}, System: fake.NewSystem(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	eng.MeasureDisk(t.Context())
	if got := eng.Heartbeat("c").GetDisk().GetFreeBytes(); got != 1<<30 {
		t.Fatalf("free after the volume walk = %d, want %d", got, int64(1<<30))
	}
	st.free.Store(40 << 30)
	eng.Sample()
	h := eng.Heartbeat("c")
	if got, want := h.GetDisk().GetFreeBytes(), int64(40<<30); got != want || h.GetDisk().GetOtherBytes() != 60<<30 {
		t.Fatalf("disk after freeing = %v, want %d free, %d other", h.GetDisk(), want, int64(60<<30))
	}
	for _, sig := range h.GetAdmission().GetSignals() {
		if sig.GetName() == "disk-free" && sig.GetValue() != 40<<30 {
			t.Fatalf("disk-free signal = %v, want %d", sig.GetValue(), int64(40<<30))
		}
	}
}
