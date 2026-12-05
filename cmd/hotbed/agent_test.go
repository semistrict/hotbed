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

func TestPersistentAgentScopedMemory(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)

	// Start two T3 sessions and a regular session.
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem")
	c.ok(nil, "session", "start", "storage-fox")
	c.setenv("T3CODE_THREAD_ID", "thread-ci-mem")
	c.ok(nil, "session", "start", "ci-owl")
	c.setenv("T3CODE_THREAD_ID", "thread-regular-mem")
	c.ok(nil, "session", "start", "plain-duck")

	// Register two persistent agents.
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem")
	a1 := &pb.PersistentAgent{}
	c.ok(a1, "agent", "set", "-s", "storage-fox", "--name", "Storage Expert", "-d", "Owns storage.")
	if !strings.Contains(a1.GetReminder(), "AGGRESSIVELY") || !strings.Contains(a1.GetReminder(), "--agent self") {
		t.Errorf("agent set reminder missing aggressive memory directive: %q", a1.GetReminder())
	}

	c.setenv("T3CODE_THREAD_ID", "thread-ci-mem")
	a2 := &pb.PersistentAgent{}
	c.ok(a2, "agent", "set", "-s", "ci-owl", "--name", "CI Watchdog", "-d", "Owns CI.")

	// Add a shared global memory with a slug we will also collide with in agent scope.
	c.setenv("T3CODE_THREAD_ID", "")
	sharedMem := &pb.Memory{}
	c.ok(sharedMem, "memory", "add", "--global", "--slug", "ports", "--summary", "Shared port list", "--body", "Global ports body.")

	// 1. Storage Expert adds an agent-scoped memory via --agent self (no --rationale required!).
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem")
	m1 := &pb.Memory{}
	c.ok(m1, "memory", "add", "-s", "storage-fox", "--agent", "self",
		"--slug", "cladefs-gc",
		"--summary", "CladeFS GC invariants and key files",
		"--body", "Check gc.go before touching refcounts.",
	)
	if m1.Scope != pb.MemoryScope_MEMORY_SCOPE_AGENT || m1.AgentId != a1.Id || m1.AgentSlug != "storage-expert" || m1.Project != "" {
		t.Fatalf("m1 = %+v", m1)
	}

	// Add a second agent-scoped memory colliding on slug "ports".
	m2 := &pb.Memory{}
	c.ok(m2, "memory", "add", "-s", "storage-fox", "--agent", "self",
		"--slug", "ports",
		"--summary", "Storage daemon internal ports",
		"--body", "Agent private ports body.",
	)

	// 2. Session start briefing:
	// - Storage Expert receives its own agent memories + aggressive reminder.
	selfSess := &pb.Session{}
	c.ok(selfSess, "session", "start", "storage-fox", "--resume")
	if selfSess.Memories == nil || len(selfSess.Memories.AgentEntries) != 2 || selfSess.Memories.AgentTotalApproved != 2 {
		t.Fatalf("selfSess.Memories = %+v", selfSess.Memories)
	}
	if !strings.Contains(selfSess.GetReminder(), "USE AGGRESSIVELY") {
		t.Errorf("persistent agent session start reminder missing USE AGGRESSIVELY: %q", selfSess.GetReminder())
	}

	// - Regular session and CI Watchdog do NOT receive Storage Expert's private memories.
	c.setenv("T3CODE_THREAD_ID", "thread-regular-mem")
	regSess := &pb.Session{}
	c.ok(regSess, "session", "start", "plain-duck", "--resume")
	if len(regSess.GetMemories().GetAgentEntries()) != 0 {
		t.Fatalf("regular session leaked agent memories: %+v", regSess.GetMemories().GetAgentEntries())
	}
	c.setenv("T3CODE_THREAD_ID", "thread-ci-mem")
	ciSess := &pb.Session{}
	c.ok(ciSess, "session", "start", "ci-owl", "--resume")
	if len(ciSess.GetMemories().GetAgentEntries()) != 0 {
		t.Fatalf("ci-owl leaked storage-expert memories: %+v", ciSess.GetMemories().GetAgentEntries())
	}

	// 3. Listing & getting:
	// - Storage Expert `memory ls --agent self` returns only its 2 private memories.
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem")
	ownList := &pb.ListMemoriesResponse{}
	c.ok(ownList, "memory", "ls", "-s", "storage-fox", "--agent", "self")
	if ownList.Total != 2 || len(ownList.Memories) != 2 {
		t.Fatalf("ownList = %d/%d, want 2", len(ownList.Memories), ownList.Total)
	}
	if ownList.Budget == nil || ownList.Budget.MaxCount != 80 {
		t.Fatalf("ownList.Budget = %+v, want agent budget maxCount=80", ownList.Budget)
	}

	// - Bare slug "ports" resolves to Storage Expert's own memory first; global/ports resolves shared.
	gotOwn := &pb.GetMemoriesResponse{}
	c.ok(gotOwn, "memory", "get", "-s", "storage-fox", "ports", "global/ports", "agent/cladefs-gc")
	if len(gotOwn.Memories) != 3 || gotOwn.Memories[0].Id != m2.Id || gotOwn.Memories[1].Id != sharedMem.Id || gotOwn.Memories[2].Id != m1.Id {
		t.Fatalf("gotOwn = %+v", gotOwn.Memories)
	}

	// - Qualified ref agent:storage-expert/cladefs-gc works from anywhere.
	c.setenv("T3CODE_THREAD_ID", "")
	gotQual := &pb.GetMemoriesResponse{}
	c.ok(gotQual, "memory", "get", "agent:storage-expert/cladefs-gc")
	if len(gotQual.Memories) != 1 || gotQual.Memories[0].Id != m1.Id {
		t.Fatalf("gotQual = %+v", gotQual.Memories)
	}

	// 4. Isolation & superseding:
	// - Another agent session (ci-owl) cannot edit or archive storage-expert's private memory.
	c.setenv("T3CODE_THREAD_ID", "thread-ci-mem")
	if _, e := c.fails("memory", "edit", "-s", "ci-owl", fmt.Sprintf("%d", m1.Id), "--summary", "hijack"); e.Code != api.CodeConflict {
		t.Fatalf("other agent edit = %v, want CONFLICT", e)
	}
	if _, e := c.fails("memory", "archive", "-s", "ci-owl", fmt.Sprintf("%d", m1.Id)); e.Code != api.CodeConflict {
		t.Fatalf("other agent archive = %v, want CONFLICT", e)
	}
	// - Agent memory cannot supersede a shared global memory.
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem")
	if _, e := c.fails("memory", "add", "-s", "storage-fox", "--agent", "self",
		"--supersede", fmt.Sprintf("%d", sharedMem.Id),
		"--slug", "hijack-global", "--summary", "nope", "--body", "nope"); e.Code != api.CodeConflict {
		t.Fatalf("agent supersede global = %v, want CONFLICT", e)
	}
	// - Agent memory CAN supersede its own agent memory, and archive without --reason.
	m1v2 := &pb.Memory{}
	c.ok(m1v2, "memory", "add", "-s", "storage-fox", "--agent", "self",
		"--supersede", fmt.Sprintf("%d", m1.Id),
		"--slug", "cladefs-gc",
		"--summary", "CladeFS GC invariants v2",
		"--body", "Updated GC notes.",
	)
	if m1v2.Scope != pb.MemoryScope_MEMORY_SCOPE_AGENT || m1v2.AgentId != a1.Id {
		t.Fatalf("m1v2 = %+v", m1v2)
	}
	c.ok(nil, "memory", "archive", "-s", "storage-fox", fmt.Sprintf("%d", m2.Id))

	// 5. Takeover preserves agent-scoped memories and instructs the new thread to load them!
	c.setenv("T3CODE_THREAD_ID", "thread-storage-mem-v2")
	c.ok(nil, "session", "start", "storage-fox-v2")
	taken := &pb.PersistentAgent{}
	c.ok(taken, "agent", "takeover", "-s", "storage-fox-v2", "storage-expert")
	if !strings.Contains(taken.GetReminder(), "1 saved agent-scoped memory") || !strings.Contains(taken.GetReminder(), "hotbed memory ls --agent self") || !strings.Contains(taken.GetReminder(), "AGGRESSIVELY") {
		t.Errorf("takeover reminder missing agent memory handoff instructions: %q", taken.GetReminder())
	}
	v2Sess := &pb.Session{}
	c.ok(v2Sess, "session", "start", "storage-fox-v2", "--resume")
	if len(v2Sess.GetMemories().GetAgentEntries()) != 1 || v2Sess.GetMemories().GetAgentEntries()[0].Id != m1v2.Id {
		t.Fatalf("v2Sess agent memories = %+v, want [%d]", v2Sess.GetMemories().GetAgentEntries(), m1v2.Id)
	}

	// 6. Ending a persistent agent session returns the aggressive wrap-up reminder.
	ended := &pb.Session{}
	c.ok(ended, "session", "end", "-s", "storage-fox-v2")
	if !strings.Contains(ended.GetReminder(), "AGGRESSIVELY") || !strings.Contains(ended.GetReminder(), "--agent self") {
		t.Errorf("persistent agent endSession reminder = %q", ended.GetReminder())
	}

	// 7. Deleting the persistent agent cleans up its agent-scoped memories cleanly.
	c.setenv("T3CODE_THREAD_ID", "")
	c.ok(nil, "agent", "rm", fmt.Sprintf("%d", a1.Id))
	if _, e := c.fails("memory", "show", fmt.Sprintf("%d", m1v2.Id)); e.Code != api.CodeNotFound {
		t.Fatalf("deleted agent memory show = %v, want NOT_FOUND", e)
	}
}
