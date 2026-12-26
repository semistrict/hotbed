package worker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cmdlog"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func mustLogPath(t *testing.T, e *Engine, id string) string {
	t.Helper()
	path, err := e.logPath(id)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// writeLogAt writes size bytes of command id's log, last written at.
func writeLogAt(t *testing.T, e *Engine, id string, size int, at time.Time) {
	t.Helper()
	path := mustLogPath(t, e, id)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func logsLeft(t *testing.T, e *Engine) []string {
	t.Helper()
	ents, err := os.ReadDir(e.logsDir())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ent := range ents {
		out = append(out, ent.Name())
	}
	return out
}

// Logs of forgotten commands go after their retention, and the oldest
// past the budget; a command the engine still has keeps its log however
// old, and a pruned log's reader hears why it is gone. A sidecar whose log
// is gone goes an hour on: one may be written before its log begins.
func TestPruneLogs(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	now := time.Now()
	writeLogAt(t, e, "expired", 10, now.Add(-8*24*time.Hour))
	if err := os.WriteFile(mustLogPath(t, e, "expired")+".dropped", []byte("1048576 2097152\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLogAt(t, e, "kept", 10, now.Add(-8*24*time.Hour))
	e.commands["kept"] = e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "kept", State: running}})
	e.commands["silent"] = e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "silent", State: running}})
	for name, at := range map[string]time.Time{
		"gone.log.dropped":       now.Add(-2 * time.Hour), // its log is gone
		"gone.log.filter":        now.Add(-2 * time.Hour), // every sidecar alike
		"early.log.filter":       now,                     // written before its log's first byte
		"early.log.tty":          now,
		"newest.log.dropped.123": now,                     // being written
		"oldest.log.dropped.456": now.Add(-2 * time.Hour), // left half written
		"gone.log.kept.dropped":  now.Add(-2 * time.Hour),
		"silent.log.filter":      now.Add(-2 * time.Hour), // it runs, and wrote nothing yet
		"old.log.kept.dropped.7": now.Add(-2 * time.Hour), // left half written
		".punch-check.789":       now.Add(-2 * time.Hour),
	} {
		path := filepath.Join(e.logsDir(), name)
		if err := os.WriteFile(path, []byte("1048576 2097152\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	writeLogAt(t, e, "oldest", 1<<20, now.Add(-3*time.Hour))
	writeLogAt(t, e, "older", 1<<20, now.Add(-2*time.Hour))
	writeLogAt(t, e, "newest", 1<<20, now.Add(-time.Hour))
	// 4 MiB long but compacted to half a MiB: it counts as what it keeps.
	writeLogAt(t, e, "compacted", 4<<20, now)
	if err := os.WriteFile(mustLogPath(t, e, "compacted")+".dropped", []byte("524288 4194304\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	e.pruneLogsTo(7*24*time.Hour, 2<<20+1<<19)
	want := []string{"compacted.log", "compacted.log.dropped", "early.log.filter", "early.log.tty", "kept.log", "newest.log", "newest.log.dropped.123", "older.log", "silent.log.filter"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Errorf("logs left %q, want %q", got, want)
	}
	_, _, err := e.Follow("expired")
	var aerr *api.Error
	if !errors.As(err, &aerr) || aerr.Code != api.CodeNotFound ||
		aerr.Message != "no log of command expired on this node: logs of ended commands are kept 7 days, and to 8.0 GiB in all" {
		t.Errorf("following a pruned log: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.logsDir(), "expired.log.dropped")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the pruned log's dropped record is left: %v", err)
	}
}

// A compacted log is budgeted by its kept bytes (excluding its punched hole),
// not its logical file size (board 7650).
func TestPruneLogsCountsCompactedLogByKeptBytes(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	now := time.Now()
	writeLogAt(t, e, "compacted", 10<<20, now.Add(-2*time.Hour))
	compactedPath := mustLogPath(t, e, "compacted")
	if _, err := cmdlog.Compact(compactedPath, cmdlog.Limit{Head: 1 << 20, Tail: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	// Restore mtime after Compact so ordering against newest is deterministic.
	if err := os.Chtimes(compactedPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	writeLogAt(t, e, "recent", 1<<20, now.Add(-time.Hour))

	// Compacted log has 10 MiB logical size but only 2 MiB kept (+ 1 MiB recent = 3 MiB <= 3.5 MiB).
	e.pruneLogsTo(7*24*time.Hour, 3<<20+1<<19)
	want := []string{"compacted.log", "compacted.log.dropped", "recent.log"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Fatalf("with compacted log within kept budget: logs left %q, want %q", got, want)
	}

	// Lower budget to 2.5 MiB so the older 2 MiB compacted log must now be pruned.
	e.pruneLogsTo(7*24*time.Hour, 2<<20+1<<19)
	want = []string{"recent.log"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Fatalf("past kept budget: logs left %q, want %q", got, want)
	}
}

// A run's kept log takes room in the budget as its own log does, and lives
// and goes with it: as long as either was written to.
func TestPruneLogsCountsWhatARunKept(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	now := time.Now()
	keep := func(id string, size int, at time.Time) {
		path := cmdlog.KeptPath(mustLogPath(t, e, id))
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	writeLogAt(t, e, "big", 10, now.Add(-3*time.Hour))
	keep("big", 2<<20, now.Add(-3*time.Hour))
	writeLogAt(t, e, "quiet", 10, now.Add(-8*24*time.Hour)) // its own output long ago,
	keep("quiet", 10, now.Add(-time.Hour))                  // but not what it kept
	writeLogAt(t, e, "recent", 1<<20, now)

	e.pruneLogsTo(7*24*time.Hour, 4<<20)
	want := []string{"big.log", "big.log.kept", "quiet.log", "quiet.log.kept", "recent.log"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Fatalf("within the budget: logs left %q, want %q", got, want)
	}
	e.pruneLogsTo(7*24*time.Hour, 2<<20)
	want = []string{"quiet.log", "quiet.log.kept", "recent.log"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Fatalf("past the budget: logs left %q, want %q", got, want)
	}
}

// A run whose filters let nothing through has no log but what it kept, which
// is then all there is of it: it stays while the run does, however long the
// commands inside it are silent, and after it as any log does.
func TestPruneLogsKeepsWhatASilentRunKept(t *testing.T) {
	t.Parallel()
	e, _ := outputEngine(t, cmdlog.Limit{})
	now := time.Now()
	e.commands["runs"] = e.newCommand(&pb.CommandRecord{Command: &pb.Command{Id: "runs", State: running}})
	for id, at := range map[string]time.Time{
		"runs":  now.Add(-8 * 24 * time.Hour),
		"ended": now.Add(-2 * time.Hour),
		"old":   now.Add(-8 * 24 * time.Hour),
	} {
		path := cmdlog.KeptPath(mustLogPath(t, e, id))
		for _, p := range []string{path, path + ".ts"} {
			if err := os.WriteFile(p, []byte("1$ make\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.pruneLogsTo(7*24*time.Hour, 1<<20)
	want := []string{"ended.log.kept", "ended.log.kept.ts", "runs.log.kept", "runs.log.kept.ts"}
	if got := logsLeft(t, e); !slices.Equal(got, want) {
		t.Fatalf("logs left %q, want %q", got, want)
	}
}
