package main

import (
	"fmt"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/skills"
)

// What a session start tells its agent: the skills it can load (hotbed's
// own first), the memories it can read, and the controller's reminders.
// Each skill and memory is one line saying when it applies; the agent reads
// the rest once one does, so the briefing stays small however much is kept.
// `hotbed session start` prints it, and `hotbed mcp` puts it in its
// instructions.

// sessionStarted is what `hotbed session start` returns: the session, which
// it embeds so --json writes it as the message it is, and whose plain text
// is the briefing (formatSessionStarted).
type sessionStarted struct {
	*pb.Session
	alreadyBound bool
}

// withBuiltinSkills puts the skills compiled into this CLI, which say how to
// use hotbed itself, ahead of the stored skills the controller briefed.
func withBuiltinSkills(sess *pb.Session) (*pb.Session, error) {
	list, err := skills.List()
	if err != nil {
		return nil, fmt.Errorf("read the built-in skills: %w", err)
	}
	b := &pb.SkillBriefing{}
	for _, s := range list {
		b.Skills = append(b.Skills, &pb.SkillDescriptor{
			Name:        s.Name,
			Scope:       pb.SkillScope_SKILL_SCOPE_BUILTIN,
			Description: s.Description,
			Uri:         builtinSkillURI(s.Name),
			FileCount:   int32(1 + len(s.References)),
		})
	}
	if stored := sess.GetSkills(); stored != nil {
		b.Skills = append(b.Skills, stored.Skills...)
		b.TotalActive = stored.TotalActive
	}
	sess.Skills = b
	return sess, nil
}

func builtinSkillURI(name string) string { return "skill://builtin/" + name + "/SKILL.md" }

// briefingHints says how the reader loads what the briefing lists.
type briefingHints struct {
	skill, memory, moreMemories, agentMemoryAdd, moreAgentMemories, boardPost, agentSend, moreAgents string
	// skillURIs puts each skill's URI after it, for an MCP client to read
	// it by.
	skillURIs bool
}

var (
	cliBriefing = briefingHints{
		skill:             "`hotbed skills get NAME`",
		memory:            "`hotbed memory get SLUG`",
		moreMemories:      "`hotbed memory ls`",
		agentMemoryAdd:    "`hotbed memory add --agent self --slug SLUG --summary \"when to read\" --body \"...\"`",
		moreAgentMemories: "`hotbed memory ls --agent self`",
		boardPost:         "`hotbed board post -p PROJECT \"@SLUG ...\"` or `hotbed board task create -p PROJECT \"@SLUG ...\"`",
		agentSend:         "`hotbed agent send SLUG \"...\"`",
		moreAgents:        "`hotbed agent ls`",
	}
	mcpBriefing = briefingHints{
		skill:             "`resources/read` of its URI, or `hotbed skills get NAME`",
		memory:            "tool `memory_get`",
		moreMemories:      "tool `memory_ls`",
		agentMemoryAdd:    "tool `memory_add` with `agent: \"self\"`",
		moreAgentMemories: "tool `memory_ls` with `agent: \"self\"`",
		boardPost:         "`hotbed board post -p PROJECT \"@SLUG ...\"` or `hotbed board task create -p PROJECT \"@SLUG ...\"`",
		agentSend:         "tool `agent_send`",
		moreAgents:        "tool `agent_ls`",
		skillURIs:         true,
	}
)

func formatSessionStarted(sess *pb.Session, alreadyBound bool) string {
	var sb strings.Builder
	sb.WriteString(sess.Id)
	if alreadyBound {
		sb.WriteString("  (already bound)")
	}
	for _, kv := range [][2]string{{"project", sess.Project}, {"model", sess.Model}, {"t3", sess.T3CodeThreadId}} {
		if kv[1] != "" {
			fmt.Fprintf(&sb, "  %s=%s", kv[0], kv[1])
		}
	}
	sb.WriteByte('\n')
	if body := formatBriefing(sess, cliBriefing); body != "" {
		sb.WriteString("\n" + body + "\n")
	}
	return sb.String()
}

// formatBriefing renders the session's skills, memories and reminder, each
// part only when it has something to say. Each line names what to read by
// the ref `skills get` or `memory get` takes; where a skill or memory is from
// is left to that call, unless two share a name.
func formatBriefing(sess *pb.Session, h briefingHints) string {
	var parts []string
	if sk := sess.GetSkills().GetSkills(); len(sk) > 0 {
		names := map[string]int{}
		for _, s := range sk {
			names[s.Name]++
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Skills (read one with %s when its description applies):", h.skill)
		for _, s := range sk {
			fmt.Fprintf(&sb, "\n  %s — %s", skillRef(s, names[s.Name] > 1), s.Description)
			if h.skillURIs {
				fmt.Fprintf(&sb, " (%s)", s.Uri)
			}
		}
		parts = append(parts, sb.String())
	}
	sharedMemorySlugs := map[string]int{}
	if m := sess.GetMemories(); len(m.GetEntries()) > 0 || m.GetOmitted() > 0 {
		for _, e := range m.Entries {
			sharedMemorySlugs[e.Slug]++
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "Memories (read one with %s when its summary applies):", h.memory)
		for _, e := range m.Entries {
			ref := e.Slug
			if sharedMemorySlugs[e.Slug] > 1 {
				ref = scopeOf(e.Project) + "/" + e.Slug
			}
			fmt.Fprintf(&sb, "\n  %s — %s", ref, e.Summary)
		}
		if m.Omitted > 0 {
			fmt.Fprintf(&sb, "\n  (+%d more, left out for room: %s)", m.Omitted, h.moreMemories)
		}
		parts = append(parts, sb.String())
	}
	if ag := sess.GetAgents(); ag != nil {
		if self := ag.GetSelf(); self != nil {
			var sb strings.Builder
			sb.WriteString("<your_persistent_identity>\n")
			fmt.Fprintf(&sb, "You are the persistent agent **%s** (slug: `%s`", sanitizeBriefingLine(self.Name, 80), sanitizeBriefingCode(self.Slug, 64))
			if self.Project != "" {
				fmt.Fprintf(&sb, ", project: %s", sanitizeBriefingLine(self.Project, 120))
			}
			sb.WriteString(").\n")
			fmt.Fprintf(&sb, "Description: %s\n", sanitizeBriefingLine(self.Description, 1000))
			fmt.Fprintf(&sb, "Other sessions across all projects see your name and description and route requests to you **board-first** by posting or creating tasks on the Hotbed board and mentioning `@%s` (which automatically notifies you). Monitor and reply/settle incoming requests on the board; you may still message other threads directly (`t3_thread_send`) when appropriate.\n", sanitizeBriefingCode(self.Slug, 64))
			fmt.Fprintf(&sb, "Persistent agent memory — USE AGGRESSIVELY: Unlike shared global/project memories (which are a last resort), your agent-scoped memories (`--agent self`) are private to you, cost other sessions nothing, and survive context compaction, restarts, and `hotbed agent takeover`. Aggressively save and maintain your domain knowledge—architecture maps, file/symbol pointers, debugging findings, ongoing investigations, decisions, domain-specific user preferences, runbooks, and open threads—with %s. Update stale entries in place (`hotbed memory edit ID` or `--supersede ID`) and archive obsolete ones (`hotbed memory archive ID`).\n", h.agentMemoryAdd)
			sb.WriteString("</your_persistent_identity>")
			parts = append(parts, sb.String())
		}
		if m := sess.GetMemories(); len(m.GetAgentEntries()) > 0 || m.GetAgentOmitted() > 0 {
			var sb strings.Builder
			sb.WriteString("<your_persistent_memories>\n")
			fmt.Fprintf(&sb, "Your private persistent-agent memories (read one with %s when its summary applies):", h.memory)
			for _, e := range m.AgentEntries {
				ref := e.Slug
				if sharedMemorySlugs[e.Slug] > 0 {
					if e.AgentSlug != "" {
						ref = "agent:" + e.AgentSlug + "/" + e.Slug
					} else {
						ref = "agent/" + e.Slug
					}
				}
				fmt.Fprintf(&sb, "\n  %s — %s", ref, e.Summary)
			}
			if m.AgentOmitted > 0 {
				fmt.Fprintf(&sb, "\n  (+%d more, left out for room: %s)", m.AgentOmitted, h.moreAgentMemories)
			}
			sb.WriteString("\n</your_persistent_memories>")
			parts = append(parts, sb.String())
		}
		if entries := ag.GetEntries(); len(entries) > 0 || ag.GetOmitted() > 0 {
			var sb strings.Builder
			sb.WriteString("<persistent_agents>\n")
			fmt.Fprintf(&sb, "These persistent agents are available across projects in Hotbed. Each keeps ongoing context for its domain. When a task, bug, or question falls under one of these agents' responsibilities, **send it through the Hotbed board first**: post or create a task on the agent's project board and `@mention` its slug (%s), which automatically notifies/wakes the agent while keeping work tracked and deduplicated on the board. Use direct messaging (`t3_thread_send` or %s) only as a fallback:\n", h.boardPost, h.agentSend)
			for _, a := range entries {
				fmt.Fprintf(&sb, "\n- **%s** (slug: `%s`", sanitizeBriefingLine(a.Name, 80), sanitizeBriefingCode(a.Slug, 64))
				if a.T3CodeThreadId != "" {
					fmt.Fprintf(&sb, ", threadId: `%s`", sanitizeBriefingCode(a.T3CodeThreadId, 240))
				}
				if a.Project != "" {
					fmt.Fprintf(&sb, ", project: %s", sanitizeBriefingLine(a.Project, 120))
				}
				fmt.Fprintf(&sb, "): %s", sanitizeBriefingLine(a.Description, 1000))
			}
			if ag.Omitted > 0 {
				fmt.Fprintf(&sb, "\n- (+%d more persistent agents omitted; use %s to inspect all.)", ag.Omitted, h.moreAgents)
			}
			sb.WriteString("\n</persistent_agents>")
			parts = append(parts, sb.String())
		}
	}
	if r := sess.GetReminder(); r != "" {
		parts = append(parts, r)
	}
	return strings.Join(parts, "\n\n")
}

func sanitizeBriefingLine(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		case r == '<':
			b.WriteString("‹")
			lastSpace = false
		case r == '>':
			b.WriteString("›")
			lastSpace = false
		case r == ' ' || r == '\t':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	cleaned := strings.TrimSpace(b.String())
	runes := []rune(cleaned)
	if len(runes) > maxRunes && maxRunes > 1 {
		return string(runes[:maxRunes-1]) + "…"
	}
	return cleaned
}

func sanitizeBriefingCode(s string, maxRunes int) string {
	return sanitizeBriefingLine(strings.ReplaceAll(s, "`", "'"), maxRunes)
}

// skillRef is what `skills get` reads s by. A built-in skill's bare name
// always reads the built-in, so only a stored skill sharing its name with
// another needs its scope.
func skillRef(s *pb.SkillDescriptor, shared bool) string {
	if !shared || s.Scope == pb.SkillScope_SKILL_SCOPE_BUILTIN {
		return s.Name
	}
	return scopeOf(s.Project) + "/" + s.Name
}

// scopeOf is the scope part of a stored skill's or memory's ref: its
// project, or global.
func scopeOf(project string) string {
	if project == "" {
		return "global"
	}
	return project
}
