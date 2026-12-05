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

// FormatMemoryMessage formats one or more newly deliverable memories into a
// concise notice for a running T3 Code thread, mirroring the session-start
// briefing (slug/ref + summary + `hotbed memory get` hint).
func FormatMemoryMessage(memories []*MemoryDelivery) string {
	ordered := slices.Clone(memories)
	slices.SortFunc(ordered, func(a, b *MemoryDelivery) int {
		if c := cmp.Compare(a.Memory.GetId(), b.Memory.GetId()); c != 0 {
			return c
		}
		return cmp.Compare(a.Memory.GetRevision(), b.Memory.GetRevision())
	})

	var b strings.Builder
	if len(ordered) == 1 {
		switch ordered[0].Event {
		case "promoted":
			b.WriteString("[Hotbed] A memory was promoted to global and now applies to this session:\n\n")
		case "moved":
			b.WriteString("[Hotbed] A memory was moved to this project and now applies to this session:\n\n")
		case "restored":
			b.WriteString("[Hotbed] A memory was restored and now applies to this session:\n\n")
		default:
			b.WriteString("[Hotbed] A new memory was added that applies to this session:\n\n")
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

		scope := "global"
		if p := strings.TrimSpace(m.GetProject()); p != "" {
			scope = p
		}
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
