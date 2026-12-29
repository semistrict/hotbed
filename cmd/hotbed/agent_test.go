package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestPersistentAgentsDisabledAndReadOnlyHistory(t *testing.T) {
	t.Parallel()
	c := newControllerOnly(t)
	c.ok(nil, "project", "add", "other")

	c.setenv("T3CODE_THREAD_ID", "thread-storage")
	c.ok(nil, "session", "start", "storage-fox")
	c.setenv("T3CODE_THREAD_ID", "thread-regular")
	c.ok(nil, "session", "start", "plain-duck", "-p", "other")

	// Seed historical persistent agents, messages, and agent-scoped memories via /__test/seed.
	a1, err := c.store.SeedAgent(t.Context(), map[string]any{
		"slug":           "storage-expert",
		"name":           "Storage Expert",
		"description":    "Owns CladeFS storage, ZFS pools, and snapshot GC.",
		"avatarSeed":     "neon-cube",
		"project":        "test",
		"t3codeThreadId": "thread-storage",
		"sessionId":      "storage-fox",
	})
	if err != nil {
		t.Fatalf("seed agent 1: %v", err)
	}
	a2, err := c.store.SeedAgent(t.Context(), map[string]any{
		"slug":           "ci-watchdog",
		"name":           "CI Watchdog",
		"description":    "Monitors CI runs and triages flaky tests across all repos.",
		"t3codeThreadId": "thread-ci",
		"archived":       true,
		"reason":         "moved to D7",
	})
	if err != nil {
		t.Fatalf("seed agent 2: %v", err)
	}
	if _, err := c.store.SeedAgentMessage(t.Context(), map[string]any{
		"agentId":       a1.Id,
		"senderSession": "plain-duck",
		"senderProject": "other",
		"body":          "ZFS pool degraded on ubu1",
	}); err != nil {
		t.Fatalf("seed agent message: %v", err)
	}
	m1, err := c.store.SeedAgentMemory(t.Context(), map[string]any{
		"agentId": a1.Id,
		"slug":    "cladefs-gc",
		"summary": "CladeFS GC invariants and key files",
		"body":    "Check gc.go before touching refcounts.",
	})
	if err != nil {
		t.Fatalf("seed agent memory: %v", err)
	}

	// 1. All 8 mutating agent commands are disabled (PLATFORM_NOT_SUPPORTED directing to D7 workstreams)
	//    while still callable by stale CLI invocations so coverage_test sees every RPC.
	disabledCalls := [][]string{
		{"agent", "set", "--name", "Orphan", "-d", "Should fail"},
		{"agent", "takeover", "storage-expert"},
		{"agent", "edit", "storage-expert", "--name", "Renamed"},
		{"agent", "archive", "storage-expert"},
		{"agent", "restore", "ci-watchdog"},
		{"agent", "rm", fmt.Sprintf("%d", a2.Id)},
		{"agent", "move", fmt.Sprintf("%d", a1.Id), "--first"},
		{"agent", "send", "storage-expert", "hello"},
	}
	for _, argv := range disabledCalls {
		code, e := c.fails(argv...)
		if code != exitError || e.Code != api.CodePlatformNotSupported ||
			!strings.Contains(e.Message, "hotbed persistent agents are disabled") ||
			!strings.Contains(e.Suggestion, "Dockyard 7") {
			t.Errorf("%v = (exit %d, %+v), want PLATFORM_NOT_SUPPORTED directing to Dockyard 7 workstreams", argv, code, e)
		}
	}

	// 2. Creating or reassigning agent-scoped memories is disabled.
	if code, e := c.fails("memory", "add", "-s", "storage-fox", "--agent", "self",
		"--slug", "new-note", "--summary", "nope", "--body", "nope"); code != exitError || e.Code != api.CodePlatformNotSupported {
		t.Errorf("memory add --agent self = (exit %d, %+v), want PLATFORM_NOT_SUPPORTED", code, e)
	}
	sharedMem := &pb.Memory{}
	c.ok(sharedMem, "memory", "add", "--global", "--slug", "ports", "--summary", "Shared port list", "--body", "Global ports body.", "--rationale", "test shared memory")
	if code, e := c.fails("memory", "edit", fmt.Sprintf("%d", sharedMem.Id), "--agent", "storage-expert"); code != exitError || e.Code != api.CodePlatformNotSupported {
		t.Errorf("memory edit --agent = (exit %d, %+v), want PLATFORM_NOT_SUPPORTED", code, e)
	}

	// 3. Read-only history remains accessible: agent ls, agent show, agent messages, and memory ls/get --agent.
	c.setenv("T3CODE_THREAD_ID", "")
	listed := &pb.ListAgentsResponse{}
	c.ok(listed, "agent", "ls", "--state", "all")
	if listed.Total != 2 || len(listed.Agents) != 2 {
		t.Fatalf("agent ls --state all = %d/%d, want 2", len(listed.Agents), listed.Total)
	}
	byProj := &pb.ListAgentsResponse{}
	c.ok(byProj, "agent", "ls", "-p", "test")
	if len(byProj.Agents) != 1 || byProj.Agents[0].Slug != "storage-expert" {
		t.Fatalf("agent ls -p test = %+v", byProj.Agents)
	}
	shown := &pb.PersistentAgent{}
	c.ok(shown, "agent", "show", "storage-expert")
	if shown.Id != a1.Id || shown.Name != "Storage Expert" || len(shown.History) == 0 {
		t.Fatalf("agent show storage-expert = %+v", shown)
	}
	msgs := &pb.ListAgentMessagesResponse{}
	c.ok(msgs, "agent", "messages", "storage-expert")
	if len(msgs.Messages) != 1 || msgs.Messages[0].Body != "ZFS pool degraded on ubu1" {
		t.Fatalf("agent messages = %+v", msgs.Messages)
	}

	memList := &pb.ListMemoriesResponse{}
	c.ok(memList, "memory", "ls", "--agent", "storage-expert")
	if memList.Total != 1 || len(memList.Memories) != 1 || memList.Memories[0].Id != m1.Id {
		t.Fatalf("memory ls --agent storage-expert = %+v", memList)
	}
	gotQual := &pb.GetMemoriesResponse{}
	c.ok(gotQual, "memory", "get", "agent:storage-expert/cladefs-gc")
	if len(gotQual.Memories) != 1 || gotQual.Memories[0].Id != m1.Id {
		t.Fatalf("memory get agent:storage-expert/cladefs-gc = %+v", gotQual.Memories)
	}

	// 4. Session start & end briefings no longer inject Hotbed persistent agents or agent-scoped memories.
	c.setenv("T3CODE_THREAD_ID", "thread-storage")
	selfSess := &pb.Session{}
	c.ok(selfSess, "session", "start", "storage-fox", "--resume")
	if selfSess.Agents != nil {
		t.Fatalf("selfSess.Agents = %+v, want nil (briefing disabled)", selfSess.Agents)
	}
	if len(selfSess.GetMemories().GetAgentEntries()) != 0 {
		t.Fatalf("selfSess.Memories.AgentEntries = %+v, want empty", selfSess.GetMemories().GetAgentEntries())
	}
	if strings.Contains(selfSess.GetReminder(), "USE AGGRESSIVELY") || strings.Contains(selfSess.GetReminder(), "--agent self") {
		t.Errorf("selfSess reminder should not include persistent-agent memory directive: %q", selfSess.GetReminder())
	}
	ended := &pb.Session{}
	c.ok(ended, "session", "end", "-s", "storage-fox")
	if strings.Contains(ended.GetReminder(), "--agent self") {
		t.Errorf("ended reminder should not include persistent-agent memory directive: %q", ended.GetReminder())
	}
}
