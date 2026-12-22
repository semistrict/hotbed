package main

import (
	"strings"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// The briefing names each skill and memory by the ref its get command takes,
// with no scope: that is for the get call to say. Only names that clash get
// their scope, so the ref still reads the one meant.
func TestBriefingNamesScopeOnlyWhenNamesClash(t *testing.T) {
	t.Parallel()
	sess := &pb.Session{
		Skills: &pb.SkillBriefing{Skills: []*pb.SkillDescriptor{
			{Name: "hotbed", Scope: pb.SkillScope_SKILL_SCOPE_BUILTIN, Description: "Built in."},
			{Name: "hotbed", Scope: pb.SkillScope_SKILL_SCOPE_PROJECT, Project: "app", Description: "Stored under a built-in's name."},
			{Name: "deploy", Scope: pb.SkillScope_SKILL_SCOPE_PROJECT, Project: "app", Repo: "github.com/org/app", Description: "The project's."},
			{Name: "deploy", Scope: pb.SkillScope_SKILL_SCOPE_GLOBAL, Description: "Everyone's."},
			{Name: "lint", Scope: pb.SkillScope_SKILL_SCOPE_GLOBAL, Description: "Unique."},
		}},
		Memories: &pb.MemoryBriefing{Entries: []*pb.MemoryIndexEntry{
			{Slug: "ports", Project: "app", Repo: "github.com/org/app", Summary: "The project's ports."},
			{Slug: "ports", Summary: "Global ports."},
			{Slug: "short-replies", Summary: "Unique."},
		}},
	}
	want := "Skills (read one with `hotbed skills get NAME` when its description applies):\n" +
		"  hotbed — Built in.\n" +
		"  app/hotbed — Stored under a built-in's name.\n" +
		"  app/deploy — The project's.\n" +
		"  global/deploy — Everyone's.\n" +
		"  lint — Unique.\n" +
		"\n" +
		"Memories (read one with `hotbed memory get SLUG` when its summary applies):\n" +
		"  app/ports — The project's ports.\n" +
		"  global/ports — Global ports.\n" +
		"  short-replies — Unique."
	if got := formatBriefing(sess, cliBriefing); got != want {
		t.Errorf("briefing =\n%s\nwant\n%s", got, want)
	}
}

func TestBriefingIncludesPersistentAgentsSelfAndRoster(t *testing.T) {
	t.Parallel()
	sess := &pb.Session{
		Memories: &pb.MemoryBriefing{
			Entries: []*pb.MemoryIndexEntry{
				{Slug: "ports", Summary: "Shared ports."},
			},
			AgentEntries: []*pb.MemoryIndexEntry{
				{Slug: "gc-invariants", Scope: pb.MemoryScope_MEMORY_SCOPE_AGENT, AgentId: 1, AgentSlug: "storage-expert", Summary: "CladeFS GC notes."},
				{Slug: "ports", Scope: pb.MemoryScope_MEMORY_SCOPE_AGENT, AgentId: 1, AgentSlug: "storage-expert", Summary: "Storage daemon ports."},
			},
			AgentOmitted:       3,
			AgentTotalApproved: 5,
		},
		Agents: &pb.AgentBriefing{
			Self: &pb.AgentIndexEntry{
				Slug:        "storage-expert",
				Name:        "Storage <Expert>",
				Project:     "hotbed",
				Description: "Owns CladeFS\nand ZFS pools.",
			},
			Entries: []*pb.AgentIndexEntry{
				{
					Slug:           "ci-watchdog",
					Name:           "CI Watchdog",
					T3CodeThreadId: "thread-ci-1",
					Project:        "other",
					Description:    "Triages flaky CI runs.",
				},
			},
			Omitted:     2,
			TotalActive: 4,
		},
	}
	got := formatBriefing(sess, cliBriefing)
	for _, wantSub := range []string{
		"<your_persistent_identity>",
		"You are the persistent agent **Storage ‹Expert›** (slug: `storage-expert`, project: hotbed).",
		"Description: Owns CladeFS and ZFS pools.",
		"route requests to you **board-first**",
		"mentioning `@storage-expert`",
		"Persistent agent memory — USE AGGRESSIVELY:",
		"`hotbed memory add --agent self --slug SLUG --summary \"when to read\" --body \"...\"`",
		"</your_persistent_identity>",
		"<your_persistent_memories>",
		"  gc-invariants — CladeFS GC notes.",
		"  agent:storage-expert/ports — Storage daemon ports.",
		"  (+3 more, left out for room: `hotbed memory ls --agent self`)",
		"</your_persistent_memories>",
		"<persistent_agents>",
		"**send it through the Hotbed board first**",
		"`hotbed board post -p PROJECT \"@SLUG ...\"`",
		"- **CI Watchdog** (slug: `ci-watchdog`, threadId: `thread-ci-1`, project: other): Triages flaky CI runs.",
		"(+2 more persistent agents omitted; use `hotbed agent ls` to inspect all.)",
		"</persistent_agents>",
	} {
		if !strings.Contains(got, wantSub) {
			t.Errorf("briefing missing %q;\ngot:\n%s", wantSub, got)
		}
	}
}
