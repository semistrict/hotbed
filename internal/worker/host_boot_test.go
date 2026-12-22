package worker

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestHostBoot(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	dir := t.TempDir()
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	open := func(id string) *Engine {
		return newInterventionEngine(t, dir, store, units, nil, &now, func(c *EngineConfig) { c.hostBootID = id })
	}
	e := open("first")
	e.Close()
	e = open("second")
	if e.boot.Quarantine != "" {
		t.Fatal("idle reboot quarantined worker")
	}
	startTestCommand(t, e, "c-live")
	e.Close()
	e = open("second")
	if e.boot.Quarantine != "" || e.state("c-live") != running {
		t.Fatal("ordinary worker restart interrupted command")
	}
	if _, err := e.Exec(t.Context(), &pb.RunCommandRequest{Id: "c-wait", WorkspaceId: "w", Args: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	e.Close()
	e = open("third")
	if e.state("c-wait") != cancelled || strings.Contains(e.boot.Quarantine, "c-wait") {
		t.Fatal("queued work must be cancelled without blaming it for the reboot")
	}
	cmd, ok := e.Command("c-live")
	if !ok || cmd.State != failed || !strings.Contains(cmd.Reason, "host rebooted") || !strings.Contains(cmd.Reason, "c-live") || e.boot.Quarantine == "" {
		t.Fatalf("expected quarantine and reboot failure, got %q and %v", e.boot.Quarantine, cmd)
	}
	e.Close()
	for _, id := range []string{"third", "fourth"} {
		e = open(id)
		if e.boot.Quarantine == "" {
			t.Fatal("restart cleared quarantine")
		}
		e.Close()
	}
	if err := os.Remove(e.bootPath()); err != nil {
		t.Fatal(err)
	}
	e = open("fourth")
	if e.boot.Quarantine != "" || e.state("c-live") != failed {
		t.Fatal("operator acknowledgement should release worker without replaying work")
	}
}

// The host can disappear before Start returns, even before the queued
// command is durable in SQLite. The node warning must stand on its own.
func TestHostBootDuringLaunch(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	dir := t.TempDir()
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	open := func(id string) *Engine {
		return newInterventionEngine(t, dir, store, units, nil, &now, func(c *EngineConfig) { c.hostBootID = id })
	}
	e := open("first")
	if err := e.recordLaunch("c-launch"); err != nil {
		t.Fatal(err)
	}
	e.Close()
	e = open("second")
	if !strings.Contains(e.boot.Quarantine, "c-launch") {
		t.Fatal("lost launch during reboot")
	}
	events, err := e.Events(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if f := ev.Feed; f != nil && f.Kind == string(feedHold) && f.Text == e.boot.Quarantine {
			return
		}
	}
	t.Fatal("missing node quarantine event")
}

func TestHostBootAfterMigration(t *testing.T) {
	t.Parallel()
	now := time.Unix(1795300000, 0)
	dir := t.TempDir()
	units, store := &fake.Units{}, &fake.Store{Root: t.TempDir()}
	open := func(id string) *Engine {
		return newInterventionEngine(t, dir, store, units, nil, &now, func(c *EngineConfig) { c.hostBootID = id })
	}
	e := open("source")
	startTestCommand(t, e, "c-moving")
	cmd, _ := e.Command("c-moving")
	ids := migratedLaunches([]*pb.MigratedCommand{{Command: cmd}, {Command: &pb.Command{Id: "c-done", State: succeeded}}})
	if len(ids) != 1 || ids[0] != "c-moving" || !e.boot.Active["c-moving"] {
		t.Fatal("migration must protect only live launches")
	}
	if _, err := e.FinalizeWorkspaceMigration(t.Context(), &pb.FinalizeWorkspaceMigrationRequest{WorkspaceId: "w"}); err != nil {
		t.Fatal(err)
	}
	e.Close()
	e = open("after")
	if e.boot.Quarantine != "" {
		t.Fatal("migrated command quarantined idle source")
	}
}
