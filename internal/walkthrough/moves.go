package walkthrough

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// Conservative exact-move thresholds modeled after meat.dev's moves.go:
// require at least 3 substantive lines and 48 non-space bytes so routine
// one-liners like `if err != nil { return err }` never create false moves.
const (
	minMoveSubstantiveRows = 3
	minMoveNonspaceBytes   = 48
)

type moveLineRef struct {
	hunkIdx int
	lineIdx int // 0-based inside ParsedHunk.Lines
	marker  byte
	norm    string
	indent  int
	subst   bool
}

type detectedHunkMove struct {
	srcHunk  int
	srcStart int // 0-based inclusive in srcHunk.Lines
	srcEnd   int
	dstHunk  int
	dstStart int // 0-based inclusive in dstHunk.Lines
	dstEnd   int
	subst    int
}

// detectAndAnnotateMoves conservatively pairs deleted blocks in one hunk with
// identical added blocks in another hunk (allowing uniform re-indentation),
// attaches bidirectional MoveLinks, and classifies pure-move hunks as FilterMoved.
func detectAndAnnotateMoves(d *ParsedDiff) {
	if len(d.Hunks) < 2 {
		return
	}

	type occ struct {
		hunkIdx int
		lineIdx int
		marker  byte
	}
	byText := make(map[string][]occ)
	hunkLines := make([][]moveLineRef, len(d.Hunks))

	for hi := range d.Hunks {
		h := &d.Hunks[hi]
		if h.FilterKind == FilterGenerated || h.FilterKind == FilterImports {
			continue
		}
		refs := make([]moveLineRef, len(h.Lines))
		for li, raw := range h.Lines {
			if len(raw) == 0 {
				continue
			}
			m := raw[0]
			body := raw[1:]
			norm, indent, subst := normalizeForMove(body)
			refs[li] = moveLineRef{
				hunkIdx: hi,
				lineIdx: li,
				marker:  m,
				norm:    norm,
				indent:  indent,
				subst:   subst,
			}
			if (m == '-' || m == '+') && subst {
				byText[norm] = append(byText[norm], occ{hunkIdx: hi, lineIdx: li, marker: m})
			}
		}
		hunkLines[hi] = refs
	}

	// Collect anchors: substantive lines occurring globally once as '-' and once
	// as '+' in different hunks.
	type anchor struct {
		srcHunk, srcLine int
		dstHunk, dstLine int
	}
	var anchors []anchor
	for _, occs := range byText {
		if len(occs) != 2 {
			continue
		}
		a, b := occs[0], occs[1]
		if a.hunkIdx == b.hunkIdx || a.marker == b.marker {
			continue
		}
		if a.marker == '+' {
			a, b = b, a
		}
		anchors = append(anchors, anchor{
			srcHunk: a.hunkIdx, srcLine: a.lineIdx,
			dstHunk: b.hunkIdx, dstLine: b.lineIdx,
		})
	}
	sort.Slice(anchors, func(i, j int) bool {
		if anchors[i].srcHunk != anchors[j].srcHunk {
			return anchors[i].srcHunk < anchors[j].srcHunk
		}
		return anchors[i].srcLine < anchors[j].srcLine
	})

	usedSrc := make(map[[2]int]bool)
	usedDst := make(map[[2]int]bool)
	var moves []detectedHunkMove

	for _, anc := range anchors {
		if usedSrc[[2]int{anc.srcHunk, anc.srcLine}] || usedDst[[2]int{anc.dstHunk, anc.dstLine}] {
			continue
		}
		srcRefs := hunkLines[anc.srcHunk]
		dstRefs := hunkLines[anc.dstHunk]
		delta := dstRefs[anc.dstLine].indent - srcRefs[anc.srcLine].indent

		sStart, sEnd := anc.srcLine, anc.srcLine
		dStart, dEnd := anc.dstLine, anc.dstLine

		matches := func(si, di int) bool {
			if si < 0 || si >= len(srcRefs) || di < 0 || di >= len(dstRefs) {
				return false
			}
			if usedSrc[[2]int{anc.srcHunk, si}] || usedDst[[2]int{anc.dstHunk, di}] {
				return false
			}
			sr, dr := srcRefs[si], dstRefs[di]
			if sr.marker != '-' || dr.marker != '+' {
				return false
			}
			if sr.norm != dr.norm {
				return false
			}
			if sr.norm != "" && dr.indent-sr.indent != delta {
				return false
			}
			return true
		}

		for matches(sStart-1, dStart-1) {
			sStart--
			dStart--
		}
		for matches(sEnd+1, dEnd+1) {
			sEnd++
			dEnd++
		}

		// Trim leading/trailing blank lines from the matched span.
		for sStart <= sEnd && srcRefs[sStart].norm == "" {
			sStart++
			dStart++
		}
		for sEnd >= sStart && srcRefs[sEnd].norm == "" {
			sEnd--
			dEnd--
		}

		substCount := 0
		nonspaceBytes := 0
		for k := 0; k <= sEnd-sStart; k++ {
			r := srcRefs[sStart+k]
			if r.subst {
				substCount++
			}
			nonspaceBytes += countNonSpace(r.norm)
		}
		if substCount < minMoveSubstantiveRows || nonspaceBytes < minMoveNonspaceBytes {
			continue
		}

		for k := 0; k <= sEnd-sStart; k++ {
			usedSrc[[2]int{anc.srcHunk, sStart + k}] = true
			usedDst[[2]int{anc.dstHunk, dStart + k}] = true
		}
		moves = append(moves, detectedHunkMove{
			srcHunk: anc.srcHunk, srcStart: sStart, srcEnd: sEnd,
			dstHunk: anc.dstHunk, dstStart: dStart, dstEnd: dEnd,
			subst: substCount,
		})
	}

	if len(moves) == 0 {
		return
	}

	movedLinesPerHunk := make(map[int]int)
	for _, mv := range moves {
		src := &d.Hunks[mv.srcHunk]
		dst := &d.Hunks[mv.dstHunk]
		srcLineStart := hunkFileLine(src, mv.srcStart, '-')
		srcLineEnd := hunkFileLine(src, mv.srcEnd, '-')
		dstLineStart := hunkFileLine(dst, mv.dstStart, '+')
		dstLineEnd := hunkFileLine(dst, mv.dstEnd, '+')

		src.Moves = append(src.Moves, MoveLink{
			PeerHunkID:    dst.ID,
			PeerPath:      dst.Path,
			PeerStartLine: dstLineStart,
			PeerEndLine:   dstLineEnd,
			Direction:     "to",
		})
		dst.Moves = append(dst.Moves, MoveLink{
			PeerHunkID:    src.ID,
			PeerPath:      src.Path,
			PeerStartLine: srcLineStart,
			PeerEndLine:   srcLineEnd,
			Direction:     "from",
		})
		movedLinesPerHunk[mv.srcHunk] += mv.subst
		movedLinesPerHunk[mv.dstHunk] += mv.subst
	}

	// Classify hunks whose substantive changes are almost entirely exact moves.
	for hi, movedSubst := range movedLinesPerHunk {
		h := &d.Hunks[hi]
		if h.FilterKind != FilterUnspecified {
			continue
		}
		totalSubst := 0
		for _, r := range hunkLines[hi] {
			if (r.marker == '+' || r.marker == '-') && r.subst {
				totalSubst++
			}
		}
		if totalSubst > 0 && movedSubst*100 >= totalSubst*85 {
			h.FilterKind = FilterMoved
			if len(h.Moves) > 0 {
				mv := h.Moves[0]
				if mv.Direction == "from" {
					h.FilterReason = fmt.Sprintf("moved from %s:%d-%d", mv.PeerPath, mv.PeerStartLine, mv.PeerEndLine)
				} else {
					h.FilterReason = fmt.Sprintf("moved to %s:%d-%d", mv.PeerPath, mv.PeerStartLine, mv.PeerEndLine)
				}
			} else {
				h.FilterReason = "moved code"
			}
		}
	}
}

func normalizeForMove(body string) (norm string, indent int, substantive bool) {
	indent = 0
	for i := 0; i < len(body); i++ {
		if body[i] == ' ' {
			indent++
		} else if body[i] == '\t' {
			indent += 4
		} else {
			break
		}
	}
	norm = strings.TrimSpace(body)
	if norm == "" {
		return "", indent, false
	}
	// A line is substantive if it contains at least 3 alphanumeric characters
	// (filters out lone braces, punctuation, `else`, etc.).
	alnum := 0
	for _, r := range norm {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		}
	}
	return norm, indent, alnum >= 3
}

func countNonSpace(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// hunkFileLine computes the 1-based file line number for hunk body index `idx`
// on either the old ('-') or new ('+') side.
func hunkFileLine(h *ParsedHunk, idx int, side byte) int32 {
	oldLn := h.OldStart
	newLn := h.NewStart
	for i := 0; i <= idx && i < len(h.Lines); i++ {
		raw := h.Lines[i]
		if len(raw) == 0 || raw[0] == '\\' {
			continue
		}
		if i == idx {
			if side == '-' {
				return oldLn
			}
			return newLn
		}
		switch raw[0] {
		case ' ':
			oldLn++
			newLn++
		case '-':
			oldLn++
		case '+':
			newLn++
		}
	}
	if side == '-' {
		return oldLn
	}
	return newLn
}
