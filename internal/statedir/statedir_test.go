package statedir

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
)

// Regression test for board 16297: Load on a missing state directory must
// match both statedir.ErrNotInitialized and fs.ErrNotExist while keeping the
// concise "<dir>: state directory is not initialized" error text.
func TestLoadMissingMatchesErrNotInitializedAndErrNotExist(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "worker")
	_, err := Load(dir)
	if err == nil {
		t.Fatal("Load on missing dir succeeded, want error")
	}
	if !errors.Is(err, ErrNotInitialized) {
		t.Errorf("errors.Is(%v, ErrNotInitialized) = false, want true", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("errors.Is(%v, fs.ErrNotExist) = false, want true", err)
	}
	if want := dir + ": " + ErrNotInitialized.Error(); err.Error() != want {
		t.Errorf("err.Error() = %q, want %q", err.Error(), want)
	}
}
