package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestPersistentAgentLifecycleBriefingAndMessaging(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "other")

	// Start sessions:
	// - storage-fox: T3 Code session in project test
	// - ci-owl: T3 Code session in project other
	// - plain-cli: non-T3 session (must be refused for agent set / takeover)
	c.setenv("T3CODE_THREAD_ID", "thread-storage")
	c.ok(nil, "session", "start", "storage-fox")
	c.setenv("T3CODE_THREAD_ID", "thread-ci")
	c.ok(nil, "session", "start", "ci-owl", "-p", "other")
	c.setenv("T3CODE_THREAD_ID", "")
	c.ok(nil, "session", "start", "plain-cli")

	// Creating a persistent agent outside a T3 Code session (no session or non-T3 session) is refused.
	if _, e := c.fails("agent", "set", "--name", "Orphan", "-d", "Should fail"); e.Code != api.CodeInvalidArgs {
		t.Fatalf("agent set without session = %v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("agent", "set", "-s", "plain-cli", "--name", "Orphan", "-d", "Should fail"); e.Code != api.CodeInvalidArgs {
		t.Fatalf("agent set without T3 thread = %v, want INVALID_ARGS", e)
	}

	// 1. Register a persistent agent from thread-storage (auto-slugify + cockpit_url).
	c.setenv("T3CODE_THREAD_ID", "thread-storage")
	a1 := &pb.PersistentAgent{}
	c.ok(a1, "agent", "set", "-s", "storage-fox",
		"--name", "Storage Expert",
		"-d", "Owns CladeFS storage, ZFS pools, and snapshot GC.",
		"--avatar-seed", "neon-cube",
	)
	if a1.Id != 1 || a1.Slug != "storage-expert" || a1.Name != "Storage Expert" || a1.Project != "test" || a1.T3CodeThreadId != "thread-storage" {
		t.Fatalf("a1 = %+v", a1)
	}
	if a1.State != pb.PersistentAgentState_PERSISTENT_AGENT_STATE_ACTIVE || a1.Revision != 1 {
		t.Fatalf("a1 state/rev = %v / %d", a1.State, a1.Revision)
	}
	if a1.CockpitUrl == "" || !strings.HasSuffix(a1.CockpitUrl, "/agents/1") {
		t.Errorf("a1 cockpitUrl = %q, want suffix /agents/1", a1.CockpitUrl)
	}
	if !strings.Contains(a1.GetReminder(), "retitle") || !strings.Contains(a1.GetReminder(), "t3_thread_update") || !strings.Contains(a1.GetReminder(), `"Storage Expert"`) {
		t.Errorf("a1 reminder = %q, want retitle instruction with t3_thread_update", a1.GetReminder())
	}

	// Upsert via `agent set` on the same T3 thread updates in place rather than duplicating.
	a1Upsert := &pb.PersistentAgent{}
	c.ok(a1Upsert, "agent", "set", "-s", "storage-fox",
		"-d", "Owns CladeFS storage, ZFS pools, base capture, and snapshot GC.",
	)
	if a1Upsert.Id != a1.Id || a1Upsert.Revision != 2 || a1Upsert.Name != "Storage Expert" {
		t.Fatalf("upsert a1 = %+v, want id=1 rev=2 name=Storage Expert", a1Upsert)
	}

	// 2. Register a second global persistent agent via `agent add` alias.
	c.setenv("T3CODE_THREAD_ID", "thread-ci")
	a2 := &pb.PersistentAgent{}
	c.ok(a2, "agent", "add", "-s", "ci-owl",
		"--name", "CI Watchdog",
		"--slug", "ci-watchdog",
		"--global",
		"-d", "Monitors CI runs and triages flaky tests across all repos.",
	)
	if a2.Id != 2 || a2.Slug != "ci-watchdog" || a2.Project != "" || a2.T3CodeThreadId != "thread-ci" {
		t.Fatalf("a2 = %+v", a2)
	}

	// Duplicate active slug is rejected with CONFLICT.
	c.setenv("T3CODE_THREAD_ID", "thread-dup")
	c.ok(nil, "session", "start", "dup-cat")
	if _, e := c.fails("agent", "set", "-s", "dup-cat", "--name", "Other CI", "--slug", "ci-watchdog", "-d", "dup"); e.Code != api.CodeConflict {
		t.Fatalf("duplicate slug err = %v, want CONFLICT", e)
	}

	// 3. List agents across all projects (default) and filtered by project/query.
	c.setenv("T3CODE_THREAD_ID", "")
	listed := &pb.ListAgentsResponse{}
	c.ok(listed, "agent", "ls")
	if listed.Total != 2 || len(listed.Agents) != 2 {
		t.Fatalf("list all = %d/%d, want 2", len(listed.Agents), listed.Total)
	}
	// Newly added agent goes to top rank: a2 first, then a1.
	if listed.Agents[0].Id != a2.Id || listed.Agents[1].Id != a1.Id {
		t.Fatalf("initial order = [%d, %d], want [%d, %d]", listed.Agents[0].Id, listed.Agents[1].Id, a2.Id, a1.Id)
	}

	// Move a1 to first and confirm order flips.
	moved := &pb.PersistentAgent{}
	c.ok(moved, "agent", "move", fmt.Sprintf("%d", a1.Id), "--first")
	listedAfterMove := &pb.ListAgentsResponse{}
	c.ok(listedAfterMove, "agent", "ls")
	if listedAfterMove.Agents[0].Id != a1.Id || listedAfterMove.Agents[1].Id != a2.Id {
		t.Fatalf("order after move --first = [%d, %d], want [%d, %d]", listedAfterMove.Agents[0].Id, listedAfterMove.Agents[1].Id, a1.Id, a2.Id)
	}

	// Filter by project and query.
	byProj := &pb.ListAgentsResponse{}
	c.ok(byProj, "agent", "ls", "-p", "test")
	if len(byProj.Agents) != 1 || byProj.Agents[0].Slug != "storage-expert" {
		t.Fatalf("filter -p test = %+v", byProj.Agents)
	}
	byQ := &pb.ListAgentsResponse{}
	c.ok(byQ, "agent", "ls", "-q", "watchdog")
	if len(byQ.Agents) != 1 || byQ.Agents[0].Slug != "ci-watchdog" {
		t.Fatalf("filter -q watchdog = %+v", byQ.Agents)
	}

	// 4. Show agent by slug, ID, thread ID, and omitted ref (resolves T3CODE_THREAD_ID).
	shown := &pb.PersistentAgent{}
	c.ok(shown, "agent", "show", "storage-expert")
	if shown.Id != a1.Id || len(shown.History) < 2 {
		t.Fatalf("show storage-expert = id %d history=%d", shown.Id, len(shown.History))
	}
	if shown.GetReminder() != "" {
		t.Errorf("show should not carry persisted reminder, got %q", shown.GetReminder())
	}
	c.setenv("T3CODE_THREAD_ID", "thread-ci")
	shownSelf := &pb.PersistentAgent{}
	c.ok(shownSelf, "agent", "show")
	if shownSelf.Id != a2.Id {
		t.Fatalf("show self = id %d, want %d", shownSelf.Id, a2.Id)
	}

	// 5. Session start briefing:
	// - Regular session in `other` sees BOTH persistent agents across projects (no self).
	c.setenv("T3CODE_THREAD_ID", "thread-regular")
	regularSess := &pb.Session{}
	c.ok(regularSess, "session", "start", "plain-duck", "-p", "other")
	if regularSess.Agents == nil || regularSess.Agents.Self != nil || len(regularSess.Agents.Entries) != 2 {
		t.Fatalf("regular session agents briefing = %+v", regularSess.Agents)
	}
	if regularSess.Agents.Entries[0].Slug != "storage-expert" || regularSess.Agents.Entries[1].Slug != "ci-watchdog" {
		t.Fatalf("briefing order = [%s, %s]", regularSess.Agents.Entries[0].Slug, regularSess.Agents.Entries[1].Slug)
	}
	// - Persistent agent's own session sees Self = storage-expert and Entries = [ci-watchdog].
	c.setenv("T3CODE_THREAD_ID", "thread-storage")
	selfSess := &pb.Session{}
	c.ok(selfSess, "session", "start", "storage-fox", "--resume")
	if selfSess.Agents == nil || selfSess.Agents.Self == nil || selfSess.Agents.Self.Slug != "storage-expert" {
		t.Fatalf("self session briefing self = %+v", selfSess.Agents)
	}
	if len(selfSess.Agents.Entries) != 1 || selfSess.Agents.Entries[0].Slug != "ci-watchdog" {
		t.Fatalf("self session briefing others = %+v", selfSess.Agents.Entries)
	}

	// 6. Edit agent with --if-revision check and clear flags.
	c.setenv("T3CODE_THREAD_ID", "")
	if _, e := c.fails("agent", "edit", "storage-expert", "--name", "Stale", "--if-revision", "1"); e.Code != api.CodeConflict {
		t.Fatalf("stale revision edit = %v, want CONFLICT", e)
	}
	edited := &pb.PersistentAgent{}
	c.ok(edited, "agent", "edit", "storage-expert",
		"--name", "CladeFS Storage Expert",
		"--clear-avatar-seed",
		"--if-revision", fmt.Sprintf("%d", moved.Revision),
	)
	if edited.Name != "CladeFS Storage Expert" || edited.AvatarSeed != "" {
		t.Fatalf("edited = %+v", edited)
	}

	// 7. Send direct message to persistent agent: persists message & delivers to live session poll!
	c.setenv("T3CODE_THREAD_ID", "thread-regular")
	sendRes := &pb.SendAgentMessageResponse{}
	c.ok(sendRes, "agent", "send", "-s", "plain-duck", "storage-expert", "ZFS pool degraded on ubu1")
	if sendRes.AgentSlug != "storage-expert" || sendRes.Message == nil || sendRes.Message.Id == 0 {
		t.Fatalf("sendRes = %+v", sendRes)
	}
	if sendRes.Delivery != "session" {
		t.Fatalf("sendRes.Delivery = %q, want session (no bridge connected in controller-only test)", sendRes.Delivery)
	}

	// List messages for storage-expert.
	msgs := &pb.ListAgentMessagesResponse{}
	c.ok(msgs, "agent", "messages", "storage-expert")
	if len(msgs.Messages) != 1 || msgs.Messages[0].Body != "ZFS pool degraded on ubu1" || msgs.Messages[0].SenderSession != "plain-duck" {
		t.Fatalf("agent messages = %+v", msgs.Messages)
	}

	// Poll on storage-fox receives the AgentMessageUpdate session event!
	polled := &pb.SessionEvents{}
	c.ok(polled, "poll", "-s", "storage-fox", "--after", "0", "--timeout", "1")
	sawAgentMsg := false
	for _, ev := range polled.Events {
		if am := ev.GetAgentMessage(); am != nil && am.AgentSlug == "storage-expert" && am.Message.GetBody() == "ZFS pool degraded on ubu1" {
			sawAgentMsg = true
		}
	}
	if !sawAgentMsg {
		t.Fatalf("storage-fox poll did not receive AgentMessageUpdate; events = %+v", polled.Events)
	}

	// 8. Takeover: a new T3 Code session takes over storage-expert, preserving its
	//    visual avatar seed, recording previous_t3code_thread_id, and rebinding session.
	c.setenv("T3CODE_THREAD_ID", "thread-storage-v2")
	c.ok(nil, "session", "start", "storage-fox-v2")
	// Taking over from a non-T3 session is refused.
	c.setenv("T3CODE_THREAD_ID", "")
	if _, e := c.fails("agent", "takeover", "-s", "plain-cli", "storage-expert"); e.Code != api.CodeInvalidArgs {
		t.Fatalf("takeover without T3 thread = %v, want INVALID_ARGS", e)
	}
	// Taking over when the calling T3 thread already holds a DIFFERENT active agent is refused.
	c.setenv("T3CODE_THREAD_ID", "thread-ci")
	if _, e := c.fails("agent", "takeover", "-s", "ci-owl", "storage-expert"); e.Code != api.CodeConflict {
		t.Fatalf("takeover while holding another agent = %v, want CONFLICT", e)
	}
	// Takeover from fresh T3 Code session storage-fox-v2 succeeds!
	c.setenv("T3CODE_THREAD_ID", "thread-storage-v2")
	taken := &pb.PersistentAgent{}
	c.ok(taken, "agent", "takeover", "-s", "storage-fox-v2", "storage-expert", "--reason", "fresh context")
	if taken.Id != a1.Id || taken.T3CodeThreadId != "thread-storage-v2" || taken.PreviousT3CodeThreadId != "thread-storage" || taken.SessionId != "storage-fox-v2" {
		t.Fatalf("taken = %+v", taken)
	}
	// Because avatarSeed was cleared in step 6, takeover freezes the old thread's default seed so the avatar stays identical.
	if taken.AvatarSeed != "CladeFS Storage Expert:thread-storage" {
		t.Fatalf("taken.AvatarSeed = %q, want preserved seed from prior thread", taken.AvatarSeed)
	}
	if !strings.Contains(taken.GetReminder(), "retitle") || !strings.Contains(taken.GetReminder(), "t3_thread_update") || !strings.Contains(taken.GetReminder(), `"CladeFS Storage Expert"`) || !strings.Contains(taken.GetReminder(), "thread-storage") {
		t.Errorf("taken reminder = %q, want retitle + previous thread handoff instructions", taken.GetReminder())
	}

	// 9. Archive (`agent clear` alias) removes agent from active roster & briefing;
	//    restore brings it back, and takeover can also reactivate an archived agent.
	c.setenv("T3CODE_THREAD_ID", "thread-ci")
	archived := &pb.PersistentAgent{}
	c.ok(archived, "agent", "clear", "--reason", "retired for now")
	if archived.State != pb.PersistentAgentState_PERSISTENT_AGENT_STATE_ARCHIVED {
		t.Fatalf("archived state = %v", archived.State)
	}
	c.setenv("T3CODE_THREAD_ID", "")
	activeOnly := &pb.ListAgentsResponse{}
	c.ok(activeOnly, "agent", "ls")
	if len(activeOnly.Agents) != 1 || activeOnly.Agents[0].Slug != "storage-expert" {
		t.Fatalf("active after archive = %+v", activeOnly.Agents)
	}

	// Sending to an archived agent is refused.
	if _, e := c.fails("agent", "send", "ci-watchdog", "hello?"); e.Code != api.CodeConflict {
		t.Fatalf("send to archived agent = %v, want CONFLICT", e)
	}

	// Restore brings it back.
	restored := &pb.PersistentAgent{}
	c.ok(restored, "agent", "restore", "ci-watchdog")
	if restored.State != pb.PersistentAgentState_PERSISTENT_AGENT_STATE_ACTIVE {
		t.Fatalf("restored state = %v", restored.State)
	}

	// Archive again and verify takeover reactivates it on a new T3 Code session.
	c.ok(nil, "agent", "archive", "ci-watchdog")
	c.setenv("T3CODE_THREAD_ID", "thread-ci-v2")
	c.ok(nil, "session", "start", "ci-owl-v2", "-p", "other")
	reactivated := &pb.PersistentAgent{}
	c.ok(reactivated, "agent", "takeover", "-s", "ci-owl-v2", "ci-watchdog")
	if reactivated.State != pb.PersistentAgentState_PERSISTENT_AGENT_STATE_ACTIVE || reactivated.T3CodeThreadId != "thread-ci-v2" {
		t.Fatalf("reactivated via takeover = %+v", reactivated)
	}

	// 10. Permanent delete (`agent rm`).
	removed := &pb.PersistentAgent{}
	c.ok(removed, "agent", "rm", fmt.Sprintf("%d", a2.Id))
	if removed.Id != a2.Id {
		t.Fatalf("removed = %+v", removed)
	}
	if _, e := c.fails("agent", "show", fmt.Sprintf("%d", a2.Id)); e.Code != api.CodeNotFound {
		t.Fatalf("show deleted agent = %v, want NOT_FOUND", e)
	}
}
