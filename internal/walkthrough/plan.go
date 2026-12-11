package walkthrough

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Plan is the compact JSON walkthrough specification authored by an agent (or
// user) against a review's immutable diff hunks. It references hunks by ID and
// never rewrites diff lines wholesale.
type Plan struct {
	Overview     string        `json:"overview"`
	OtherSummary string        `json:"other_summary,omitempty"`
	Steps        []PlanStep    `json:"steps"`
	Demoted      []DemotedHunk `json:"demoted,omitempty"`
}

// PlanStep is one narrative chapter in a Plan.
type PlanStep struct {
	Title     string         `json:"title"`
	Kind      string         `json:"kind,omitempty"` // core, supporting, tests, other
	Narrative string         `json:"narrative,omitempty"`
	Hunks     []PlanStepHunk `json:"hunks"`
}

// PlanStepHunk places one hunk (or sub-hunk slice) into a step with optional
// commentary and meat.dev-style folds.
type PlanStepHunk struct {
	HunkID    string     `json:"hunk_id"`
	Note      string     `json:"note,omitempty"`
	LineStart int32      `json:"line_start,omitempty"`
	LineEnd   int32      `json:"line_end,omitempty"`
	Folds     []PlanFold `json:"folds,omitempty"`
}

// PlanFold collapses 1-based inclusive line indices inside a hunk (or slice)
// into one expandable "..." row.
type PlanFold struct {
	StartLine int32  `json:"start_line"`
	EndLine   int32  `json:"end_line"`
	Reason    string `json:"reason,omitempty"`
}

// DemotedHunk explicitly moves a hunk to the final "Other changes" step with
// an explanation of why it is non-essential.
type DemotedHunk struct {
	HunkID string `json:"hunk_id"`
	Reason string `json:"reason,omitempty"`
}

// CommitDiff is one commit from `git rev-list --reverse base..head`.
type CommitDiff struct {
	SHA     string
	Subject string
	Body    string
	Diff    string
}

// ParsePlan decodes a JSON walkthrough Plan with strict error reporting.
func ParsePlan(data []byte) (*Plan, error) {
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("invalid walkthrough plan JSON: %w", err)
	}
	return &p, nil
}

// CompilePlan compiles an agent-authored Plan against the immutable ParsedDiff.
// Every referenced hunk_id, sub-hunk slice, and fold is validated against the
// original diff. Any hunk (or unclaimed changed lines of a split hunk) not
// placed in a narrative step — plus all auto-filtered imports, generated files,
// moved hunks, and explicitly demoted boilerplate — is automatically gathered
// into the final "Other changes (non-essential)" step so 100% of the diff is
// accounted for.
func CompilePlan(diff *ParsedDiff, plan *Plan, reviewID int32, base, head string) (*pb.ReviewWalkthrough, error) {
	if diff == nil {
		diff = &ParsedDiff{}
	}
	if plan == nil {
		return nil, fmt.Errorf("walkthrough plan is nil")
	}
	hunkByID := make(map[string]*ParsedHunk, len(diff.Hunks))
	hunkOrder := make(map[string]int, len(diff.Hunks))
	for i := range diff.Hunks {
		h := &diff.Hunks[i]
		hunkByID[h.ID] = h
		hunkOrder[h.ID] = i
	}

	// Track which 1-based lines of each hunk have been claimed by narrative steps.
	claimed := make(map[string][]bool, len(diff.Hunks))
	wholeClaimed := make(map[string]bool, len(diff.Hunks))
	demotedReasons := make(map[string]string, len(plan.Demoted))

	for _, d := range plan.Demoted {
		id := strings.TrimSpace(d.HunkID)
		if id == "" {
			return nil, fmt.Errorf("demoted entry missing hunk_id")
		}
		if _, ok := hunkByID[id]; !ok {
			return nil, fmt.Errorf("demoted hunk %q not found in diff (have %d hunks: H1..H%d)", id, len(diff.Hunks), len(diff.Hunks))
		}
		demotedReasons[id] = strings.TrimSpace(d.Reason)
	}

	var steps []*pb.WalkthroughStep
	var explicitOtherHunks []*pb.StepHunk

	for si, ps := range plan.Steps {
		title := strings.TrimSpace(ps.Title)
		if title == "" {
			return nil, fmt.Errorf("step %d missing title", si+1)
		}
		kind, err := parseStepKind(ps.Kind)
		if err != nil {
			return nil, fmt.Errorf("step %d (%s): %w", si+1, title, err)
		}
		var stepHunks []*pb.StepHunk
		for hi, ph := range ps.Hunks {
			id := strings.TrimSpace(ph.HunkID)
			h, ok := hunkByID[id]
			if !ok {
				return nil, fmt.Errorf("step %d (%s) hunk %d: unknown hunk_id %q (diff has %d hunks)", si+1, title, hi+1, id, len(diff.Hunks))
			}
			nLines := int32(len(h.Lines))
			ls, le := ph.LineStart, ph.LineEnd
			if ls != 0 || le != 0 {
				if ls <= 0 {
					ls = 1
				}
				if le <= 0 {
					le = nLines
				}
				if ls > le || ls < 1 || le > nLines {
					return nil, fmt.Errorf("step %d (%s) hunk %s: line range %d..%d out of bounds (hunk has %d lines)", si+1, title, id, ls, le, nLines)
				}
			}
			sliceLen := nLines
			if ls > 0 {
				sliceLen = le - ls + 1
			}
			folds, err := compileFolds(ph.Folds, sliceLen, fmt.Sprintf("step %d (%s) hunk %s", si+1, title, id))
			if err != nil {
				return nil, err
			}

			sh := &pb.StepHunk{
				HunkId:    id,
				Note:      strings.TrimSpace(ph.Note),
				Folds:     folds,
				LineStart: ls,
				LineEnd:   le,
			}
			if kind == pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER {
				sh.FilterKind = toProtoFilterKind(h.FilterKind)
				if sh.FilterKind == pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL || sh.FilterKind == pb.DiffFilterKind_DIFF_FILTER_KIND_UNSPECIFIED {
					sh.FilterKind = pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE
				}
				sh.FilterReason = h.FilterReason
				if sh.Note != "" && sh.FilterReason == "" {
					sh.FilterReason = sh.Note
				}
				explicitOtherHunks = append(explicitOtherHunks, sh)
			} else {
				sh.FilterKind = pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL
				stepHunks = append(stepHunks, sh)
			}

			// Mark claimed lines (whether whole hunk or sub-hunk slice).
			if ls == 0 && le == 0 {
				wholeClaimed[id] = true
			} else {
				marks := claimed[id]
				if marks == nil {
					marks = make([]bool, len(h.Lines))
					claimed[id] = marks
				}
				for idx := ls - 1; idx < le; idx++ {
					marks[idx] = true
				}
			}
		}

		if kind == pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER {
			continue
		}
		if len(stepHunks) == 0 && strings.TrimSpace(ps.Narrative) == "" {
			continue
		}
		steps = append(steps, &pb.WalkthroughStep{
			Index:     int32(len(steps) + 1),
			Title:     title,
			Narrative: strings.TrimSpace(ps.Narrative),
			Kind:      kind,
			Hunks:     stepHunks,
		})
	}

	// Sweep every remaining / demoted / filtered hunk (and unclaimed changed
	// sub-ranges of split hunks) into the final "Other changes" step.
	otherHunks := append([]*pb.StepHunk{}, explicitOtherHunks...)
	for i := range diff.Hunks {
		h := &diff.Hunks[i]
		if wholeClaimed[h.ID] {
			continue
		}
		if marks := claimed[h.ID]; marks != nil {
			// Emit any unclaimed contiguous sub-range that contains at least one
			// changed ('+' or '-') line so split hunks never drop edits silently.
			otherHunks = append(otherHunks, unclaimedSlices(h, marks)...)
			continue
		}
		fk := toProtoFilterKind(h.FilterKind)
		reason := h.FilterReason
		if r, ok := demotedReasons[h.ID]; ok {
			fk = pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE
			if r != "" {
				reason = r
			} else if reason == "" {
				reason = "demoted non-essential change"
			}
		} else if fk == pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL || fk == pb.DiffFilterKind_DIFF_FILTER_KIND_UNSPECIFIED {
			fk = pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE
			if reason == "" {
				reason = "other non-essential change"
			}
		}
		otherHunks = append(otherHunks, &pb.StepHunk{
			HunkId:       h.ID,
			FilterKind:   fk,
			FilterReason: reason,
		})
	}

	// Sort "Other changes" hunks cleanly by category (boilerplate -> moved ->
	// imports -> generated) then original diff order.
	sort.SliceStable(otherHunks, func(i, j int) bool {
		pi, pj := otherSortPriority(otherHunks[i].FilterKind), otherSortPriority(otherHunks[j].FilterKind)
		if pi != pj {
			return pi < pj
		}
		return hunkOrder[otherHunks[i].HunkId] < hunkOrder[otherHunks[j].HunkId]
	})

	otherSummary := strings.TrimSpace(plan.OtherSummary)
	if len(otherHunks) > 0 {
		if otherSummary == "" {
			otherSummary = summarizeOtherHunks(otherHunks, hunkByID)
		}
		steps = append(steps, &pb.WalkthroughStep{
			Index:     int32(len(steps) + 1),
			Title:     "Other changes (non-essential)",
			Narrative: otherSummary,
			Kind:      pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER,
			Hunks:     otherHunks,
		})
	}

	wt := buildWalkthroughProto(reviewID, strings.TrimSpace(plan.Overview), otherSummary, base, head, diff, steps)
	return wt, nil
}

// BuildFromDiff creates an immediate deterministic meat.dev-filtered
// walkthrough from a unified diff: Step 1 holds all essential hunks, and
// Step 2 ("Other changes (non-essential)") holds imports, generated files, and
// exact moved code.
func BuildFromDiff(diff *ParsedDiff, reviewID int32, title, base, head string) *pb.ReviewWalkthrough {
	if diff == nil {
		diff = &ParsedDiff{}
	}
	var essential []*pb.StepHunk
	var other []*pb.StepHunk
	hunkByID := make(map[string]*ParsedHunk, len(diff.Hunks))
	for i := range diff.Hunks {
		h := &diff.Hunks[i]
		hunkByID[h.ID] = h
		if h.FilterKind == FilterEssential || h.FilterKind == FilterUnspecified {
			essential = append(essential, &pb.StepHunk{
				HunkId:     h.ID,
				FilterKind: pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL,
			})
		} else {
			other = append(other, &pb.StepHunk{
				HunkId:       h.ID,
				FilterKind:   toProtoFilterKind(h.FilterKind),
				FilterReason: h.FilterReason,
			})
		}
	}

	var steps []*pb.WalkthroughStep
	if len(essential) > 0 {
		steps = append(steps, &pb.WalkthroughStep{
			Index:     1,
			Title:     "Essential changes",
			Narrative: "Substantive changes after deterministic meat.dev filtering (imports, generated files, and pure code moves set aside into Other changes).",
			Kind:      pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_CORE,
			Hunks:     essential,
		})
	}
	otherSummary := ""
	if len(other) > 0 {
		sort.SliceStable(other, func(i, j int) bool {
			return otherSortPriority(other[i].FilterKind) < otherSortPriority(other[j].FilterKind)
		})
		otherSummary = summarizeOtherHunks(other, hunkByID)
		steps = append(steps, &pb.WalkthroughStep{
			Index:     int32(len(steps) + 1),
			Title:     "Other changes (non-essential)",
			Narrative: otherSummary,
			Kind:      pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER,
			Hunks:     other,
		})
	}
	overview := strings.TrimSpace(title)
	if overview == "" {
		overview = "Auto-filtered diff walkthrough."
	}
	return buildWalkthroughProto(reviewID, overview, otherSummary, base, head, diff, steps)
}

// BuildFromCommits turns an ordered commit sequence (oldest first, as from
// `git rev-list --reverse base..head`) into a commit-by-commit walkthrough
// where each commit's essential hunks form one step and all meat.dev-filtered
// non-essential hunks across all commits are swept into the final "Other
// changes (non-essential)" step.
func BuildFromCommits(commits []CommitDiff, fullDiff *ParsedDiff, reviewID int32, title, base, head string) *pb.ReviewWalkthrough {
	if len(commits) == 0 {
		return BuildFromDiff(fullDiff, reviewID, title, base, head)
	}

	combined := &ParsedDiff{}
	fileIndexByPath := make(map[string]int)
	if fullDiff != nil {
		for _, f := range fullDiff.Files {
			fileIndexByPath[f.Path] = len(combined.Files)
			cp := f
			cp.HunkIndices = nil
			combined.Files = append(combined.Files, cp)
		}
	}

	var steps []*pb.WalkthroughStep
	var other []*pb.StepHunk
	hunkByID := make(map[string]*ParsedHunk)

	for ci, cm := range commits {
		parsed := parseUnifiedDiffWithPrefix(cm.Diff, fmt.Sprintf("C%dH", ci+1))
		var stepHunks []*pb.StepHunk
		for i := range parsed.Hunks {
			h := parsed.Hunks[i]
			fi, ok := fileIndexByPath[h.Path]
			if !ok {
				pf := parsed.Files[h.FileIndex]
				pf.HunkIndices = nil
				fi = len(combined.Files)
				fileIndexByPath[h.Path] = fi
				combined.Files = append(combined.Files, pf)
			}
			h.FileIndex = fi
			combined.Hunks = append(combined.Hunks, h)
			idx := len(combined.Hunks) - 1
			combined.Files[fi].HunkIndices = append(combined.Files[fi].HunkIndices, idx)
			hunkByID[h.ID] = &combined.Hunks[idx]

			if h.FilterKind == FilterEssential || h.FilterKind == FilterUnspecified {
				stepHunks = append(stepHunks, &pb.StepHunk{
					HunkId:     h.ID,
					FilterKind: pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL,
				})
			} else {
				other = append(other, &pb.StepHunk{
					HunkId:       h.ID,
					FilterKind:   toProtoFilterKind(h.FilterKind),
					FilterReason: h.FilterReason,
				})
			}
		}
		if len(stepHunks) == 0 {
			continue
		}
		stepTitle := strings.TrimSpace(cm.Subject)
		if stepTitle == "" {
			stepTitle = fmt.Sprintf("Commit %s", shortSHA(cm.SHA))
		}
		steps = append(steps, &pb.WalkthroughStep{
			Index:     int32(len(steps) + 1),
			Title:     stepTitle,
			Narrative: strings.TrimSpace(cm.Body),
			Kind:      pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_CORE,
			Hunks:     stepHunks,
			Commit:    cm.SHA,
		})
	}

	otherSummary := ""
	if len(other) > 0 {
		sort.SliceStable(other, func(i, j int) bool {
			return otherSortPriority(other[i].FilterKind) < otherSortPriority(other[j].FilterKind)
		})
		otherSummary = summarizeOtherHunks(other, hunkByID)
		steps = append(steps, &pb.WalkthroughStep{
			Index:     int32(len(steps) + 1),
			Title:     "Other changes (non-essential)",
			Narrative: otherSummary,
			Kind:      pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER,
			Hunks:     other,
		})
	}

	overview := strings.TrimSpace(title)
	if overview == "" {
		overview = fmt.Sprintf("Walkthrough built from %d commit(s).", len(commits))
	}
	return buildWalkthroughProto(reviewID, overview, otherSummary, base, head, combined, steps)
}

func compileFolds(in []PlanFold, sliceLen int32, label string) ([]*pb.HunkFold, error) {
	if len(in) == 0 {
		return nil, nil
	}
	cp := append([]PlanFold(nil), in...)
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].StartLine != cp[j].StartLine {
			return cp[i].StartLine < cp[j].StartLine
		}
		return cp[i].EndLine < cp[j].EndLine
	})
	out := make([]*pb.HunkFold, 0, len(cp))
	var prevEnd int32
	for _, f := range cp {
		if f.StartLine < 1 || f.EndLine < f.StartLine || f.EndLine > sliceLen {
			return nil, fmt.Errorf("%s: fold %d..%d out of bounds (1..%d)", label, f.StartLine, f.EndLine, sliceLen)
		}
		if f.StartLine <= prevEnd {
			return nil, fmt.Errorf("%s: overlapping folds at line %d", label, f.StartLine)
		}
		prevEnd = f.EndLine
		out = append(out, &pb.HunkFold{
			StartLine: f.StartLine,
			EndLine:   f.EndLine,
			Reason:    strings.TrimSpace(f.Reason),
		})
	}
	return out, nil
}

func unclaimedSlices(h *ParsedHunk, claimed []bool) []*pb.StepHunk {
	var out []*pb.StepHunk
	n := len(h.Lines)
	for i := 0; i < n; {
		if claimed[i] {
			i++
			continue
		}
		start := i
		hasChange := false
		for i < n && !claimed[i] {
			if len(h.Lines[i]) > 0 && (h.Lines[i][0] == '+' || h.Lines[i][0] == '-') {
				hasChange = true
			}
			i++
		}
		if hasChange {
			out = append(out, &pb.StepHunk{
				HunkId:       h.ID,
				LineStart:    int32(start + 1),
				LineEnd:      int32(i),
				FilterKind:   pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE,
				FilterReason: "remaining lines of split hunk",
			})
		}
	}
	return out
}

func parseStepKind(s string) (pb.WalkthroughStepKind, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "core":
		return pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_CORE, nil
	case "supporting", "wiring", "api", "ui":
		return pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_SUPPORTING, nil
	case "tests", "test", "docs":
		return pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_TESTS, nil
	case "other", "non-essential", "boilerplate":
		return pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER, nil
	default:
		return pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_UNSPECIFIED, fmt.Errorf("unknown step kind %q (want core, supporting, tests, or other)", s)
	}
}

func toProtoFilterKind(k FilterKind) pb.DiffFilterKind {
	switch k {
	case FilterEssential:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_ESSENTIAL
	case FilterImports:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_IMPORTS
	case FilterGenerated:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_GENERATED
	case FilterMoved:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_MOVED
	case FilterBoilerplate:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE
	default:
		return pb.DiffFilterKind_DIFF_FILTER_KIND_UNSPECIFIED
	}
}

func otherSortPriority(k pb.DiffFilterKind) int {
	switch k {
	case pb.DiffFilterKind_DIFF_FILTER_KIND_BOILERPLATE:
		return 0
	case pb.DiffFilterKind_DIFF_FILTER_KIND_MOVED:
		return 1
	case pb.DiffFilterKind_DIFF_FILTER_KIND_IMPORTS:
		return 2
	case pb.DiffFilterKind_DIFF_FILTER_KIND_GENERATED:
		return 3
	default:
		return 4
	}
}

func summarizeOtherHunks(other []*pb.StepHunk, hunkByID map[string]*ParsedHunk) string {
	var boilerplate, moved, imports, generated int
	for _, sh := range other {
		switch sh.FilterKind {
		case pb.DiffFilterKind_DIFF_FILTER_KIND_IMPORTS:
			imports++
		case pb.DiffFilterKind_DIFF_FILTER_KIND_GENERATED:
			generated++
		case pb.DiffFilterKind_DIFF_FILTER_KIND_MOVED:
			moved++
		default:
			boilerplate++
		}
	}
	var parts []string
	if boilerplate > 0 {
		parts = append(parts, fmt.Sprintf("%d boilerplate/demoted", boilerplate))
	}
	if moved > 0 {
		parts = append(parts, fmt.Sprintf("%d moved", moved))
	}
	if imports > 0 {
		parts = append(parts, fmt.Sprintf("%d import-only", imports))
	}
	if generated > 0 {
		parts = append(parts, fmt.Sprintf("%d generated", generated))
	}
	if len(parts) == 0 {
		return "Non-essential changes set aside from the core walkthrough."
	}
	return fmt.Sprintf("Non-essential hunks set aside: %s.", strings.Join(parts, ", "))
}

func buildWalkthroughProto(
	reviewID int32,
	overview, otherSummary, base, head string,
	diff *ParsedDiff,
	steps []*pb.WalkthroughStep,
) *pb.ReviewWalkthrough {
	files := make([]*pb.DiffFile, len(diff.Files))
	for i, f := range diff.Files {
		files[i] = &pb.DiffFile{
			Path:         f.Path,
			OldPath:      f.OldPath,
			Status:       f.Status,
			Additions:    f.Additions,
			Deletions:    f.Deletions,
			Language:     f.Language,
			FilterKind:   toProtoFilterKind(f.FilterKind),
			FilterReason: f.FilterReason,
		}
	}

	hunks := make([]*pb.DiffHunk, len(diff.Hunks))
	hunkByID := make(map[string]*ParsedHunk, len(diff.Hunks))
	for i := range diff.Hunks {
		h := &diff.Hunks[i]
		hunkByID[h.ID] = h
		var moves []*pb.MoveRef
		for _, mv := range h.Moves {
			moves = append(moves, &pb.MoveRef{
				PeerHunkId:    mv.PeerHunkID,
				PeerPath:      mv.PeerPath,
				PeerStartLine: mv.PeerStartLine,
				PeerEndLine:   mv.PeerEndLine,
				Direction:     mv.Direction,
			})
		}
		hunks[i] = &pb.DiffHunk{
			Id:            h.ID,
			Path:          h.Path,
			OldPath:       h.OldPath,
			OldStart:      h.OldStart,
			OldCount:      h.OldCount,
			NewStart:      h.NewStart,
			NewCount:      h.NewCount,
			HeaderContext: h.HeaderContext,
			Content:       strings.Join(h.Lines, "\n"),
			Additions:     h.Additions,
			Deletions:     h.Deletions,
			FilterKind:    toProtoFilterKind(h.FilterKind),
			FilterReason:  h.FilterReason,
			Moves:         moves,
		}
	}

	stats := computeStats(diff, steps, hunkByID)
	return &pb.ReviewWalkthrough{
		ReviewId:     reviewID,
		Overview:     overview,
		OtherSummary: otherSummary,
		Base:         base,
		Head:         head,
		Steps:        steps,
		Files:        files,
		Hunks:        hunks,
		Stats:        stats,
	}
}

func computeStats(diff *ParsedDiff, steps []*pb.WalkthroughStep, hunkByID map[string]*ParsedHunk) *pb.WalkthroughStats {
	st := &pb.WalkthroughStats{
		TotalFiles: int32(len(diff.Files)),
		TotalHunks: int32(len(diff.Hunks)),
	}
	for _, h := range diff.Hunks {
		st.TotalChangedLines += h.Additions + h.Deletions
	}

	essentialFiles := make(map[string]bool)
	essentialHunks := make(map[string]bool)
	otherHunks := make(map[string]bool)

	for _, step := range steps {
		isOther := step.Kind == pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER
		for _, sh := range step.Hunks {
			h, ok := hunkByID[sh.HunkId]
			if !ok {
				continue
			}
			changed := countChangedLines(h, sh.LineStart, sh.LineEnd)
			if isOther {
				otherHunks[h.ID] = true
				switch sh.FilterKind {
				case pb.DiffFilterKind_DIFF_FILTER_KIND_IMPORTS:
					st.ImportsLines += changed
				case pb.DiffFilterKind_DIFF_FILTER_KIND_GENERATED:
					st.GeneratedLines += changed
				case pb.DiffFilterKind_DIFF_FILTER_KIND_MOVED:
					st.MovedLines += changed
				default:
					st.BoilerplateLines += changed
				}
			} else {
				essentialFiles[h.Path] = true
				essentialHunks[h.ID] = true
				st.EssentialChangedLines += changed
				for _, f := range sh.Folds {
					baseOffset := int32(0)
					if sh.LineStart > 0 {
						baseOffset = sh.LineStart - 1
					}
					st.FoldedChangedLines += countChangedLines(h, baseOffset+f.StartLine, baseOffset+f.EndLine)
				}
			}
		}
	}

	st.EssentialFiles = int32(len(essentialFiles))
	st.EssentialHunks = int32(len(essentialHunks))
	st.OtherHunks = int32(len(otherHunks))
	return st
}

func countChangedLines(h *ParsedHunk, lineStart, lineEnd int32) int32 {
	if lineStart <= 0 && lineEnd <= 0 {
		return h.Additions + h.Deletions
	}
	if lineStart < 1 {
		lineStart = 1
	}
	if lineEnd <= 0 || int(lineEnd) > len(h.Lines) {
		lineEnd = int32(len(h.Lines))
	}
	var count int32
	for i := lineStart - 1; i < lineEnd; i++ {
		if len(h.Lines[i]) > 0 && (h.Lines[i][0] == '+' || h.Lines[i][0] == '-') {
			count++
		}
	}
	return count
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
