package t3bridge

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// FormatWakeMessage formats one or more answered/dismissed Hotbed questions
// into a concise, actionable wake message for a T3 Code thread.
func FormatWakeMessage(questions []*pb.Question) string {
	ordered := slices.Clone(questions)
	slices.SortFunc(ordered, func(a, b *pb.Question) int {
		return cmp.Compare(a.GetId(), b.GetId())
	})

	var b strings.Builder
	if len(ordered) == 1 {
		q := ordered[0]
		if q.GetState() == pb.QuestionState_QUESTION_STATE_DISMISSED {
			b.WriteString("[Hotbed] Your Hotbed question was dismissed:\n\n")
		} else {
			b.WriteString("[Hotbed] Your Hotbed question was answered:\n\n")
		}
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d of your Hotbed questions were updated:\n\n", len(ordered))
	}

	ackIDs := make([]string, 0, len(ordered))
	for _, q := range ordered {
		ackIDs = append(ackIDs, strconv.Itoa(int(q.GetId())))
		header := strings.TrimSpace(q.GetPrompt().GetHeader())
		title := strings.TrimSpace(q.GetPrompt().GetQuestion())
		switch {
		case header != "" && title != "":
			fmt.Fprintf(&b, "- **#%d (%s)** — %s\n", q.GetId(), header, title)
		case header != "":
			fmt.Fprintf(&b, "- **#%d (%s)**\n", q.GetId(), header)
		case title != "":
			fmt.Fprintf(&b, "- **#%d** — %s\n", q.GetId(), title)
		default:
			fmt.Fprintf(&b, "- **#%d**\n", q.GetId())
		}

		switch q.GetState() {
		case pb.QuestionState_QUESTION_STATE_DISMISSED:
			reason := strings.TrimSpace(q.GetDismissed().GetReason())
			if reason == "" {
				reason = "(no reason given)"
			}
			fmt.Fprintf(&b, "  - **Dismissed:** %s\n", reason)
		default:
			ans := q.GetAnswer()
			if picked := ans.GetPicked(); len(picked) > 0 {
				fmt.Fprintf(&b, "  - **Picked:** %s\n", strings.Join(picked, ", "))
			}
			if other := strings.TrimSpace(ans.GetOther()); other != "" {
				fmt.Fprintf(&b, "  - **Other:** %s\n", other)
			}
			if notes := strings.TrimSpace(ans.GetNotes()); notes != "" {
				fmt.Fprintf(&b, "  - **Notes:** %s\n", notes)
			}
		}
	}

	b.WriteString("\n")
	if len(ordered) == 1 {
		b.WriteString("Please review and act on this response, then acknowledge it with:\n")
	} else {
		b.WriteString("Please review and act on these responses, then acknowledge them with:\n")
	}
	fmt.Fprintf(&b, "`hotbed question ack %s`\n", strings.Join(ackIDs, " "))
	return b.String()
}

// FormatInterventionMessage formats one or more external command stop/pause
// interventions into a concise wake message for the owning T3 Code thread.
func FormatInterventionMessage(ivs []*InterventionNotice) string {
	ordered := slices.Clone(ivs)
	slices.SortFunc(ordered, func(a, b *InterventionNotice) int {
		if c := cmp.Compare(a.At, b.At); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CommandID, b.CommandID); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})

	var b strings.Builder
	if len(ordered) == 1 {
		iv := ordered[0]
		verb := "stopped"
		if iv.Kind == "pause" {
			verb = "paused"
		}
		who := strings.TrimSpace(iv.By)
		if who == "" {
			who = "a user"
		}
		fmt.Fprintf(&b, "[Hotbed] Your command `%s` was %s by %s:\n\n", iv.CommandID, verb, who)
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d of your Hotbed commands were intervened on:\n\n", len(ordered))
	}

	for _, iv := range ordered {
		verb := "stopped"
		if iv.Kind == "pause" {
			verb = "paused"
		}
		who := strings.TrimSpace(iv.By)
		if who == "" {
			who = "a user"
		}
		fmt.Fprintf(&b, "- **Command `%s`** (%s by %s)\n", iv.CommandID, verb, who)
		if argv := strings.TrimSpace(iv.Argv); argv != "" {
			if len(argv) > 160 {
				argv = argv[:157] + "..."
			}
			fmt.Fprintf(&b, "  - **Argv:** `%s`\n", argv)
		}
		if reason := strings.TrimSpace(iv.Comment); reason != "" {
			fmt.Fprintf(&b, "  - **Reason:** %s\n", reason)
		}
		if iv.Diagnosed {
			fmt.Fprintf(&b, "  - **Diagnostics:** `hotbed diagnostics %s`\n", iv.CommandID)
		}
		fmt.Fprintf(&b, "  - **Output:** `hotbed output %s`\n", iv.CommandID)
		if iv.Kind == "pause" {
			if iv.SessionID != "" {
				fmt.Fprintf(&b, "  - **Resume:** `hotbed resume -s %s %s`\n", iv.SessionID, iv.CommandID)
			} else {
				fmt.Fprintf(&b, "  - **Resume:** `hotbed resume %s`\n", iv.CommandID)
			}
		}
	}

	b.WriteString("\nPlease review and respond or adjust your run accordingly.\n")
	return b.String()
}

// FormatWakePayload formats any combination of pending questions and command
// interventions for a T3 Code thread.
func FormatWakePayload(questions []*pb.Question, ivs []*InterventionNotice) string {
	switch {
	case len(questions) > 0 && len(ivs) > 0:
		return FormatInterventionMessage(ivs) + "\n---\n\n" + FormatWakeMessage(questions)
	case len(ivs) > 0:
		return FormatInterventionMessage(ivs)
	default:
		return FormatWakeMessage(questions)
	}
}

// FormatMemoryMessage formats any combination of newly deliverable and revoked
// memories into a concise notice for a running T3 Code thread.
func FormatMemoryMessage(memories []*MemoryDelivery) string {
	var added, revoked []*MemoryDelivery
	for _, d := range memories {
		if d.IsRevocation() {
			revoked = append(revoked, d)
		} else {
			added = append(added, d)
		}
	}
	switch {
	case len(revoked) > 0 && len(added) > 0:
		return formatRevokedMemories(revoked) + "\n---\n\n" + formatAddedMemories(added)
	case len(revoked) > 0:
		return formatRevokedMemories(revoked)
	default:
		return formatAddedMemories(added)
	}
}

func sortMemoryDeliveries(memories []*MemoryDelivery) []*MemoryDelivery {
	ordered := slices.Clone(memories)
	slices.SortFunc(ordered, func(a, b *MemoryDelivery) int {
		if c := cmp.Compare(a.Memory.GetId(), b.Memory.GetId()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Memory.GetRevision(), b.Memory.GetRevision()); c != 0 {
			return c
		}
		return cmp.Compare(a.Event, b.Event)
	})
	return ordered
}

func memoryScopeLabel(m *pb.MemoryIndexEntry) string {
	if m.GetScope() == pb.MemoryScope_MEMORY_SCOPE_AGENT {
		if slug := strings.TrimSpace(m.GetAgentSlug()); slug != "" {
			return "agent:" + slug
		}
		return fmt.Sprintf("agent:#%d", m.GetAgentId())
	}
	if p := strings.TrimSpace(m.GetProject()); p != "" {
		return p
	}
	return "global"
}

func formatAddedMemories(memories []*MemoryDelivery) string {
	ordered := sortMemoryDeliveries(memories)

	var b strings.Builder
	if len(ordered) == 1 {
		isAgent := ordered[0].Memory.GetScope() == pb.MemoryScope_MEMORY_SCOPE_AGENT
		switch ordered[0].Event {
		case "promoted":
			b.WriteString("[Hotbed] A memory was promoted to global and now applies to this session:\n\n")
		case "moved":
			if isAgent {
				b.WriteString("[Hotbed] A memory was moved to your persistent agent memory and now applies to this session:\n\n")
			} else {
				b.WriteString("[Hotbed] A memory was moved to this project and now applies to this session:\n\n")
			}
		case "restored":
			b.WriteString("[Hotbed] A memory was restored and now applies to this session:\n\n")
		default:
			if isAgent {
				b.WriteString("[Hotbed] A new persistent agent memory was added for you:\n\n")
			} else {
				b.WriteString("[Hotbed] A new memory was added that applies to this session:\n\n")
			}
		}
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d new memories apply to this session:\n\n", len(ordered))
	}

	refs := make([]string, 0, len(ordered))
	for _, d := range ordered {
		m := d.Memory
		ref := strings.TrimSpace(d.Ref)
		if ref == "" {
			ref = m.GetSlug()
		}
		refs = append(refs, ref)

		scope := memoryScopeLabel(m)
		supersedes := ""
		if len(d.SupersedesIDs) > 0 {
			parts := make([]string, 0, len(d.SupersedesIDs))
			for _, id := range d.SupersedesIDs {
				parts = append(parts, "#"+strconv.Itoa(int(id)))
			}
			supersedes = ", supersedes " + strings.Join(parts, ", ")
		}
		fmt.Fprintf(&b, "- **`%s`** (%s, #%d%s) — %s\n", ref, scope, m.GetId(), supersedes, strings.TrimSpace(m.GetSummary()))
	}

	b.WriteString("\n")
	if len(refs) == 1 {
		fmt.Fprintf(&b, "Read it with `hotbed memory get %s` if its summary applies to your current work. No reply is needed if it does not apply.\n", refs[0])
	} else {
		fmt.Fprintf(&b, "Read any that apply to your current work with:\n`hotbed memory get %s`\nNo reply is needed if they do not apply.\n", strings.Join(refs, " "))
	}
	return b.String()
}

func formatRevokedMemories(memories []*MemoryDelivery) string {
	ordered := sortMemoryDeliveries(memories)

	var b strings.Builder
	if len(ordered) == 1 {
		isAgent := ordered[0].Memory.GetScope() == pb.MemoryScope_MEMORY_SCOPE_AGENT
		switch ordered[0].Event {
		case "deleted":
			b.WriteString("[Hotbed] A memory that applied to this session was deleted (revoked):\n\n")
		case "unscoped":
			if isAgent {
				b.WriteString("[Hotbed] A memory was removed from your persistent agent memory:\n\n")
			} else {
				b.WriteString("[Hotbed] A memory no longer applies to this session's project:\n\n")
			}
		case "superseded":
			b.WriteString("[Hotbed] A memory that applied to this session was superseded and no longer applies here:\n\n")
		default:
			b.WriteString("[Hotbed] A memory that applied to this session was archived (revoked):\n\n")
		}
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d memories that applied to this session were revoked:\n\n", len(ordered))
	}

	for _, d := range ordered {
		m := d.Memory
		ref := strings.TrimSpace(d.Ref)
		if ref == "" {
			ref = m.GetSlug()
		}
		scope := memoryScopeLabel(m)
		if len(ordered) > 1 && d.Event != "" {
			fmt.Fprintf(&b, "- **`%s`** (%s, #%d, %s) — %s\n", ref, scope, m.GetId(), d.Event, strings.TrimSpace(m.GetSummary()))
		} else {
			fmt.Fprintf(&b, "- **`%s`** (%s, #%d) — %s\n", ref, scope, m.GetId(), strings.TrimSpace(m.GetSummary()))
		}
		if reason := strings.TrimSpace(d.Reason); reason != "" {
			fmt.Fprintf(&b, "  - **Reason:** %s\n", reason)
		}
	}

	b.WriteString("\n")
	if len(ordered) == 1 {
		b.WriteString("Do not follow this memory anymore. No reply is needed unless it affects your current work.\n")
	} else {
		b.WriteString("Do not follow these memories anymore. No reply is needed unless they affect your current work.\n")
	}
	return b.String()
}

func sanitizeTagLine(s string, maxRunes int) string {
	var b strings.Builder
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

func sanitizeTagCode(s string, maxRunes int) string {
	return sanitizeTagLine(strings.ReplaceAll(s, "`", "'"), maxRunes)
}

func formatAgentBullet(a *pb.AgentIndexEntry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- **%s** (slug: `%s`", sanitizeTagLine(a.GetName(), 80), sanitizeTagCode(a.GetSlug(), 64))
	if tid := strings.TrimSpace(a.GetT3CodeThreadId()); tid != "" {
		fmt.Fprintf(&b, ", threadId: `%s`", sanitizeTagCode(tid, 240))
	}
	if proj := strings.TrimSpace(a.GetProject()); proj != "" {
		fmt.Fprintf(&b, ", project: %s", sanitizeTagLine(proj, 120))
	}
	fmt.Fprintf(&b, "): %s", sanitizeTagLine(a.GetDescription(), 1000))
	return b.String()
}

// FormatAgentUpdatesMessage formats persistent agent self-identity and roster
// changes into a concise notice for a running T3 Code thread.
func FormatAgentUpdatesMessage(updates []*AgentDelivery) string {
	ordered := slices.Clone(updates)
	slices.SortFunc(ordered, func(a, b *AgentDelivery) int {
		if a.IsSelf != b.IsSelf {
			if a.IsSelf {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.Agent.GetId(), b.Agent.GetId()); c != 0 {
			return c
		}
		return cmp.Compare(a.Agent.GetRevision(), b.Agent.GetRevision())
	})

	var parts []string
	var upserts, removals []*AgentDelivery
	for _, u := range ordered {
		if u.IsSelf {
			var sb strings.Builder
			sb.WriteString("<your_persistent_identity_update>\n")
			if u.IsRemoval() {
				name := strings.TrimSpace(u.PreviousName)
				if name == "" {
					name = strings.TrimSpace(u.Agent.GetName())
				}
				if u.Event == "taken_over" {
					if name != "" {
						fmt.Fprintf(&sb, "Another T3 Code session has taken over your persistent agent identity (**%s**).\n", sanitizeTagLine(name, 80))
					} else {
						sb.WriteString("Another T3 Code session has taken over your persistent agent identity.\n")
					}
				} else if name != "" {
					fmt.Fprintf(&sb, "Your persistent agent identity (**%s**) has been cleared.\n", sanitizeTagLine(name, 80))
				} else {
					sb.WriteString("Your persistent agent identity has been cleared.\n")
				}
				if reason := strings.TrimSpace(u.Reason); reason != "" {
					fmt.Fprintf(&sb, "Reason: %s\n", sanitizeTagLine(reason, 400))
				}
				sb.WriteString("You are now a regular thread and are no longer listed in other sessions' persistent agent roster.\n")
			} else {
				fmt.Fprintf(&sb, "Your persistent agent identity is now **%s** (slug: `%s`", sanitizeTagLine(u.Agent.GetName(), 80), sanitizeTagCode(u.Agent.GetSlug(), 64))
				if proj := strings.TrimSpace(u.Agent.GetProject()); proj != "" {
					fmt.Fprintf(&sb, ", project: %s", sanitizeTagLine(proj, 120))
				}
				sb.WriteString(").\n")
				fmt.Fprintf(&sb, "Description: %s\n", sanitizeTagLine(u.Agent.GetDescription(), 1000))
				fmt.Fprintf(&sb, "Immediately retitle this T3 Code thread to match: call `t3_thread_update` with `action: \"rename\"` and `title: %q` (omit `threadId` for this thread).\n", sanitizeTagLine(u.Agent.GetName(), 80))
				fmt.Fprintf(&sb, "Other sessions across all projects see this name and description and route requests to you **board-first** by posting or creating tasks on the Hotbed board and mentioning `@%s` (which automatically notifies you). Monitor and reply/settle incoming requests on the board; you may still message other threads directly (`t3_thread_send`) when appropriate.\n", sanitizeTagCode(u.Agent.GetSlug(), 64))
				sb.WriteString("Use persistent agent-scoped memory AGGRESSIVELY (`hotbed memory add --agent self --slug SLUG --summary \"when to read\" --body \"...\"`) to persist your domain knowledge, mental models, file/symbol pointers, debugging findings, decisions, and ongoing state across compactions and takeovers.\n")
			}
			sb.WriteString("</your_persistent_identity_update>")
			parts = append(parts, sb.String())
			continue
		}
		if u.IsRemoval() {
			removals = append(removals, u)
		} else {
			upserts = append(upserts, u)
		}
	}

	if len(upserts) > 0 || len(removals) > 0 {
		var sb strings.Builder
		sb.WriteString("<persistent_agents_update>\n")
		if len(upserts) > 0 {
			sb.WriteString("Persistent agent available (created or updated):\n")
			for _, u := range upserts {
				sb.WriteString(formatAgentBullet(u.Agent))
				sb.WriteByte('\n')
			}
			sb.WriteString("Route work to it **board-first** by posting or creating a task on its project's Hotbed board and mentioning `@<slug>` (which automatically notifies/wakes it). Use direct messaging (`t3_thread_send` or `hotbed agent send SLUG \"...\"`) only as a fallback.\n")
		}
		if len(removals) > 0 {
			if len(upserts) > 0 {
				sb.WriteByte('\n')
			}
			for _, u := range removals {
				name := strings.TrimSpace(u.PreviousName)
				if name == "" {
					name = strings.TrimSpace(u.Agent.GetName())
				}
				label := fmt.Sprintf("**%s** (slug: `%s`", sanitizeTagLine(name, 80), sanitizeTagCode(u.Agent.GetSlug(), 64))
				if tid := strings.TrimSpace(u.Agent.GetT3CodeThreadId()); tid != "" {
					label += fmt.Sprintf(", threadId: `%s`", sanitizeTagCode(tid, 240))
				}
				label += ")"
				fmt.Fprintf(&sb, "Persistent agent no longer active: %s. Do not route new requests to it as a persistent agent.\n", label)
			}
		}
		sb.WriteString("</persistent_agents_update>")
		parts = append(parts, sb.String())
	}

	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n") + "\nNo reply is needed unless this affects your current work.\n"
}

// FormatDirectAgentMessages formats one or more direct messages sent to a
// persistent agent via `hotbed agent send` or the cockpit.
func FormatDirectAgentMessages(msgs []*AgentMessageDelivery) string {
	ordered := slices.Clone(msgs)
	slices.SortFunc(ordered, func(a, b *AgentMessageDelivery) int {
		return cmp.Compare(a.Message.GetId(), b.Message.GetId())
	})

	var b strings.Builder
	if len(ordered) == 1 {
		m := ordered[0]
		fmt.Fprintf(&b, "[Hotbed] Message for persistent agent **%s** (`%s`):\n\n", sanitizeTagLine(m.AgentName, 80), sanitizeTagCode(m.AgentSlug, 64))
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d messages for persistent agent **%s** (`%s`):\n\n", len(ordered), sanitizeTagLine(ordered[0].AgentName, 80), sanitizeTagCode(ordered[0].AgentSlug, 64))
	}

	for i, d := range ordered {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		msg := d.Message
		var fromParts []string
		if s := strings.TrimSpace(msg.GetSenderSession()); s != "" {
			fromParts = append(fromParts, "session `"+sanitizeTagCode(s, 64)+"`")
		}
		if l := strings.TrimSpace(msg.GetSenderLogin()); l != "" {
			fromParts = append(fromParts, sanitizeTagLine(l, 80))
		}
		if p := strings.TrimSpace(msg.GetSenderProject()); p != "" {
			fromParts = append(fromParts, "project "+sanitizeTagLine(p, 80))
		}
		if tid := strings.TrimSpace(msg.GetSenderT3CodeThreadId()); tid != "" {
			fromParts = append(fromParts, "t3 thread `"+sanitizeTagCode(tid, 240)+"`")
		}
		from := "user"
		if len(fromParts) > 0 {
			from = strings.Join(fromParts, ", ")
		}
		fmt.Fprintf(&b, "**From:** %s (message #%d)\n\n%s\n", from, msg.GetId(), strings.TrimSpace(msg.GetBody()))
	}
	return b.String()
}

func reviewVerdictLabel(v pb.ReviewVerdict) string {
	switch v {
	case pb.ReviewVerdict_REVIEW_VERDICT_APPROVE:
		return "Approved"
	case pb.ReviewVerdict_REVIEW_VERDICT_REQUEST_CHANGES:
		return "Request changes"
	default:
		return "Comment"
	}
}

func reviewQuickLabel(q pb.QuickResponse) string {
	switch q {
	case pb.QuickResponse_QUICK_RESPONSE_VERIFY:
		return "verify"
	case pb.QuickResponse_QUICK_RESPONSE_FIX_IF_VERIFIED:
		return "fix if verified"
	case pb.QuickResponse_QUICK_RESPONSE_FILE_ISSUE:
		return "file issue"
	case pb.QuickResponse_QUICK_RESPONSE_WONT_FIX:
		return "won't fix"
	default:
		return ""
	}
}

func reviewCommentAnchor(ev *pb.ReviewEvent) string {
	if ev.GetFindingId() != 0 {
		return fmt.Sprintf("Finding #%d", ev.GetFindingId())
	}
	if p := strings.TrimSpace(ev.GetPath()); p != "" {
		loc := p
		if ev.GetStartLine() > 0 {
			if ev.GetEndLine() > ev.GetStartLine() {
				loc = fmt.Sprintf("%s:%d-%d", p, ev.GetStartLine(), ev.GetEndLine())
			} else {
				loc = fmt.Sprintf("%s:%d", p, ev.GetStartLine())
			}
		}
		var ctx []string
		if ev.GetLineSide() == "deletions" {
			ctx = append(ctx, "old")
		}
		if ev.GetWalkthroughStep() > 0 {
			ctx = append(ctx, fmt.Sprintf("step %d", ev.GetWalkthroughStep()))
		}
		if len(ctx) > 0 {
			return fmt.Sprintf("`%s` (%s)", loc, strings.Join(ctx, ", "))
		}
		return fmt.Sprintf("`%s`", loc)
	}
	if ev.GetWalkthroughStep() > 0 {
		if h := strings.TrimSpace(ev.GetHunkId()); h != "" {
			return fmt.Sprintf("Step %d (`%s`)", ev.GetWalkthroughStep(), h)
		}
		return fmt.Sprintf("Step %d", ev.GetWalkthroughStep())
	}
	if h := strings.TrimSpace(ev.GetHunkId()); h != "" {
		return fmt.Sprintf("Hunk `%s`", h)
	}
	return "General"
}

// FormatReviewBatchMessage formats one or more submitted PR review batches
// (verdict, overall comment, and inline comments) into a clear, actionable
// wake message for the owning T3 Code thread.
func FormatReviewBatchMessage(deliveries []*ReviewDelivery) string {
	ordered := slices.Clone(deliveries)
	slices.SortFunc(ordered, func(a, c *ReviewDelivery) int {
		return cmp.Compare(a.Batch.GetId(), c.Batch.GetId())
	})

	var b strings.Builder
	if len(ordered) == 1 {
		rb := ordered[0].Batch
		title := strings.TrimSpace(rb.GetReviewTitle())
		verdict := reviewVerdictLabel(rb.GetVerdict())
		if title != "" {
			fmt.Fprintf(&b, "[Hotbed] PR review feedback on **#%d** (%s) — %s\n\n", rb.GetReviewId(), verdict, sanitizeTagLine(title, 120))
		} else {
			fmt.Fprintf(&b, "[Hotbed] PR review feedback on **#%d** (%s)\n\n", rb.GetReviewId(), verdict)
		}
	} else {
		fmt.Fprintf(&b, "[Hotbed] %d PR review feedback submissions:\n\n", len(ordered))
	}

	reviewIDs := make([]int32, 0, len(ordered))
	seenReview := map[int32]bool{}
	for i, d := range ordered {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		rb := d.Batch
		if !seenReview[rb.GetReviewId()] {
			seenReview[rb.GetReviewId()] = true
			reviewIDs = append(reviewIDs, rb.GetReviewId())
		}
		if len(ordered) > 1 {
			title := strings.TrimSpace(rb.GetReviewTitle())
			verdict := reviewVerdictLabel(rb.GetVerdict())
			if title != "" {
				fmt.Fprintf(&b, "### Review #%d (%s) — %s\n\n", rb.GetReviewId(), verdict, sanitizeTagLine(title, 120))
			} else {
				fmt.Fprintf(&b, "### Review #%d (%s)\n\n", rb.GetReviewId(), verdict)
			}
		}
		if u := strings.TrimSpace(rb.GetCockpitUrl()); u != "" {
			fmt.Fprintf(&b, "**Review:** %s\n", u)
		}
		if body := strings.TrimSpace(rb.GetBody()); body != "" {
			fmt.Fprintf(&b, "\n**Overall comment:**\n%s\n", body)
		}
		if comments := rb.GetComments(); len(comments) > 0 {
			fmt.Fprintf(&b, "\n**Inline comments (%d):**\n", len(comments))
			for _, ev := range comments {
				anchor := reviewCommentAnchor(ev)
				var textParts []string
				if q := reviewQuickLabel(ev.GetQuick()); q != "" {
					textParts = append(textParts, "["+q+"]")
				}
				if t := strings.TrimSpace(ev.GetText()); t != "" {
					textParts = append(textParts, t)
				}
				text := strings.Join(textParts, " ")
				if text == "" {
					text = "(empty)"
				}
				// Indent multi-line comment bodies cleanly under the bullet.
				text = strings.ReplaceAll(text, "\n", "\n  ")
				fmt.Fprintf(&b, "- %s: %s\n", anchor, text)
			}
		}
	}

	b.WriteString("\nPlease review and address this feedback.")
	if len(reviewIDs) == 1 {
		fmt.Fprintf(&b, " Inspect full thread with `hotbed review responses %d` or reply with `hotbed review respond %d \"...\"`.\n", reviewIDs[0], reviewIDs[0])
	} else {
		b.WriteByte('\n')
	}
	return b.String()
}
