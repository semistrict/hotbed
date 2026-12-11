// Package walkthrough parses immutable unified git diffs into addressable hunks,
// applies deterministic meat.dev-style noise filters (generated files, lockfiles,
// import-only hunks, and exact cross-hunk code moves), and compiles hunk-based
// PR narrative walkthroughs with a final "Other changes (non-essential)" step
// so 100% of the diff remains auditable.
package walkthrough

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// MaxGeneratedHunkBytes caps raw patch storage for a single auto-classified
// generated/lockfile file so huge lockfiles or protobuf outputs do not exceed
// controller storage budgets while still preserving file stats and visibility.
const MaxGeneratedHunkBytes = 48 * 1024

// FilterKind mirrors hotbed.v1.DiffFilterKind without coupling the parser to
// protobuf internals.
type FilterKind int

const (
	FilterUnspecified FilterKind = iota
	FilterEssential
	FilterImports
	FilterGenerated
	FilterMoved
	FilterBoilerplate
)

// MoveLink represents a conservative exact-move match between two hunks.
type MoveLink struct {
	PeerHunkID    string
	PeerPath      string
	PeerStartLine int32
	PeerEndLine   int32
	Direction     string // "from" (destination) or "to" (source)
}

// ParsedFile is one file entry from a unified git diff.
type ParsedFile struct {
	Path         string
	OldPath      string
	Status       string // added, modified, deleted, renamed, binary
	Additions    int32
	Deletions    int32
	Language     string
	FilterKind   FilterKind
	FilterReason string
	HunkIndices  []int
}

// ParsedHunk is one immutable unified diff hunk.
type ParsedHunk struct {
	ID            string
	FileIndex     int
	Path          string
	OldPath       string
	OldStart      int32
	OldCount      int32
	NewStart      int32
	NewCount      int32
	HeaderContext string
	Lines         []string // body lines prefixed with ' ', '+', '-', or '\'
	Additions     int32
	Deletions     int32
	FilterKind    FilterKind
	FilterReason  string
	Moves         []MoveLink
}

// ParsedDiff is the parsed and deterministically analyzed unified diff.
type ParsedDiff struct {
	Files []ParsedFile
	Hunks []ParsedHunk
}

// ParseUnifiedDiff parses standard `git diff --src-prefix=a/ --dst-prefix=b/`
// output into addressable files and hunks and runs deterministic meat.dev-style
// noise classification (generated files, imports, exact cross-hunk moves).
func ParseUnifiedDiff(raw string) *ParsedDiff {
	return parseUnifiedDiffWithPrefix(raw, "H")
}

func parseUnifiedDiffWithPrefix(raw string, idPrefix string) *ParsedDiff {
	out := &ParsedDiff{}
	if strings.TrimSpace(raw) == "" {
		return out
	}

	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var curFile *ParsedFile
	var curFileIdx = -1
	var curHunk *ParsedHunk
	var fileRawBytes int
	var fileGeneratedTruncated bool

	flushHunk := func() {
		if curHunk == nil {
			return
		}
		if !fileGeneratedTruncated {
			out.Hunks = append(out.Hunks, *curHunk)
			idx := len(out.Hunks) - 1
			out.Files[curFileIdx].HunkIndices = append(out.Files[curFileIdx].HunkIndices, idx)
		}
		curHunk = nil
	}

	finishFile := func() {
		flushHunk()
		if curFile == nil {
			return
		}
		if curFile.Status == "" {
			curFile.Status = "modified"
		}
		if curFile.Path == "" {
			curFile.Path = curFile.OldPath
		}
		curFile.Language = DetectLanguage(curFile.Path)
		if curFile.FilterKind == FilterUnspecified {
			if kind, reason := classifyGeneratedFile(curFile, out.Hunks); kind != FilterUnspecified {
				curFile.FilterKind = kind
				curFile.FilterReason = reason
			}
		}
		if curFile.FilterKind == FilterGenerated && fileRawBytes > MaxGeneratedHunkBytes && len(curFile.HunkIndices) > 0 {
			// Replace large generated file hunks with a single compact summary hunk
			// while preserving accurate file addition/deletion totals.
			firstIdx := curFile.HunkIndices[0]
			summary := ParsedHunk{
				FileIndex:     curFileIdx,
				Path:          curFile.Path,
				OldPath:       curFile.OldPath,
				HeaderContext: fmt.Sprintf("generated file (%d lines added, %d deleted — omitted)", curFile.Additions, curFile.Deletions),
				Lines: []string{
					fmt.Sprintf(" [generated file diff omitted: +%d -%d lines in %s]", curFile.Additions, curFile.Deletions, curFile.Path),
				},
				Additions:    curFile.Additions,
				Deletions:    curFile.Deletions,
				FilterKind:   FilterGenerated,
				FilterReason: curFile.FilterReason,
			}
			out.Hunks = append(out.Hunks[:firstIdx], summary)
			curFile.HunkIndices = []int{firstIdx}
		}
		curFile = nil
		curFileIdx = -1
		fileRawBytes = 0
		fileGeneratedTruncated = false
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			finishFile()
			oldPath, newPath := parseDiffGitPaths(line)
			f := ParsedFile{
				Path:    newPath,
				OldPath: oldPath,
				Status:  "modified",
			}
			out.Files = append(out.Files, f)
			curFileIdx = len(out.Files) - 1
			curFile = &out.Files[curFileIdx]
			if kind, reason := classifyGeneratedPath(curFile.Path); kind == FilterGenerated {
				curFile.FilterKind = kind
				curFile.FilterReason = reason
			}
			continue
		}

		if curFile == nil {
			continue
		}

		if curHunk == nil {
			switch {
			case strings.HasPrefix(line, "new file mode "):
				curFile.Status = "added"
			case strings.HasPrefix(line, "deleted file mode "):
				curFile.Status = "deleted"
			case strings.HasPrefix(line, "rename from "):
				curFile.Status = "renamed"
				curFile.OldPath = unquoteGitPath(strings.TrimPrefix(line, "rename from "))
			case strings.HasPrefix(line, "rename to "):
				curFile.Status = "renamed"
				curFile.Path = unquoteGitPath(strings.TrimPrefix(line, "rename to "))
			case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
				curFile.Status = "binary"
				if curFile.FilterKind == FilterUnspecified {
					curFile.FilterKind = FilterGenerated
					curFile.FilterReason = "binary file"
				}
			case strings.HasPrefix(line, "--- "):
				p := parseHeaderPath(strings.TrimPrefix(line, "--- "))
				if p == "/dev/null" {
					curFile.Status = "added"
				} else if p != "" {
					curFile.OldPath = p
				}
			case strings.HasPrefix(line, "+++ "):
				p := parseHeaderPath(strings.TrimPrefix(line, "+++ "))
				if p == "/dev/null" {
					curFile.Status = "deleted"
				} else if p != "" {
					curFile.Path = p
				}
			case strings.HasPrefix(line, "@@ "):
				oldStart, oldCount, newStart, newCount, ctxText, ok := parseHunkHeader(line)
				if ok {
					curHunk = &ParsedHunk{
						FileIndex:     curFileIdx,
						Path:          curFile.Path,
						OldPath:       curFile.OldPath,
						OldStart:      oldStart,
						OldCount:      oldCount,
						NewStart:      newStart,
						NewCount:      newCount,
						HeaderContext: ctxText,
						FilterKind:    curFile.FilterKind,
						FilterReason:  curFile.FilterReason,
					}
				}
			}
			continue
		}

		// Inside an active hunk.
		if strings.HasPrefix(line, "@@ ") {
			flushHunk()
			oldStart, oldCount, newStart, newCount, ctxText, ok := parseHunkHeader(line)
			if ok {
				curHunk = &ParsedHunk{
					FileIndex:     curFileIdx,
					Path:          curFile.Path,
					OldPath:       curFile.OldPath,
					OldStart:      oldStart,
					OldCount:      oldCount,
					NewStart:      newStart,
					NewCount:      newCount,
					HeaderContext: ctxText,
					FilterKind:    curFile.FilterKind,
					FilterReason:  curFile.FilterReason,
				}
			}
			continue
		}

		if len(line) > 0 && (line[0] == '+' || line[0] == '-' || line[0] == ' ' || line[0] == '\\') {
			fileRawBytes += len(line) + 1
			switch line[0] {
			case '+':
				curHunk.Additions++
				curFile.Additions++
			case '-':
				curHunk.Deletions++
				curFile.Deletions++
			}
			if curFile.FilterKind == FilterGenerated && fileRawBytes > MaxGeneratedHunkBytes {
				fileGeneratedTruncated = true
				continue
			}
			curHunk.Lines = append(curHunk.Lines, line)
		}
	}
	finishFile()

	// Assign stable sequential hunk IDs (H1, H2, ...).
	for i := range out.Hunks {
		out.Hunks[i].ID = fmt.Sprintf("%s%d", idPrefix, i+1)
		f := &out.Files[out.Hunks[i].FileIndex]
		if out.Hunks[i].Path == "" {
			out.Hunks[i].Path = f.Path
		}
		if out.Hunks[i].FilterKind == FilterUnspecified && f.FilterKind != FilterUnspecified {
			out.Hunks[i].FilterKind = f.FilterKind
			out.Hunks[i].FilterReason = f.FilterReason
		}
	}

	// Run deterministic meat.dev-style filters on hunks:
	// 1. Import-only hunks
	for i := range out.Hunks {
		h := &out.Hunks[i]
		if h.FilterKind != FilterUnspecified {
			continue
		}
		if reason, ok := classifyImportOnlyHunk(h); ok {
			h.FilterKind = FilterImports
			h.FilterReason = reason
		}
	}

	// 2. Exact cross-hunk move detection (meat.dev moves.go + Devin Review)
	detectAndAnnotateMoves(out)

	// 3. Default remaining hunks and files to essential.
	for i := range out.Hunks {
		if out.Hunks[i].FilterKind == FilterUnspecified {
			out.Hunks[i].FilterKind = FilterEssential
		}
	}
	for i := range out.Files {
		f := &out.Files[i]
		if f.FilterKind != FilterUnspecified {
			continue
		}
		if len(f.HunkIndices) == 0 {
			f.FilterKind = FilterEssential
			continue
		}
		allKind := out.Hunks[f.HunkIndices[0]].FilterKind
		same := true
		for _, hi := range f.HunkIndices[1:] {
			if out.Hunks[hi].FilterKind != allKind {
				same = false
				break
			}
		}
		if same && allKind != FilterEssential {
			f.FilterKind = allKind
			f.FilterReason = out.Hunks[f.HunkIndices[0]].FilterReason
		} else {
			f.FilterKind = FilterEssential
		}
	}

	return out
}

func parseDiffGitPaths(line string) (oldPath, newPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	// Handle quoted paths ("a/..." "b/...") or standard space-separated a/... b/...
	parts := splitGitTwoPaths(rest)
	if len(parts) == 2 {
		return stripABPrefix(unquoteGitPath(parts[0]), "a/"), stripABPrefix(unquoteGitPath(parts[1]), "b/")
	}
	return "", ""
}

func splitGitTwoPaths(s string) []string {
	var out []string
	i := 0
	for i < len(s) && len(out) < 2 {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '"' {
			start := i
			i++
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				i++
			}
			out = append(out, s[start:i])
		} else {
			// For unquoted paths, find " b/" separator if splitting first path.
			if len(out) == 0 {
				if sep := strings.Index(s[i:], " b/"); sep > 0 {
					out = append(out, s[i:i+sep])
					i += sep + 1
					continue
				}
			}
			start := i
			for i < len(s) && s[i] != ' ' {
				i++
			}
			out = append(out, s[start:i])
		}
	}
	return out
}

func parseHeaderPath(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '\t'); idx >= 0 {
		s = s[:idx]
	}
	s = unquoteGitPath(s)
	if s == "/dev/null" {
		return s
	}
	s = stripABPrefix(s, "a/")
	s = stripABPrefix(s, "b/")
	return s
}

func stripABPrefix(p, prefix string) string {
	return strings.TrimPrefix(p, prefix)
}

func unquoteGitPath(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
	}
	return s
}

// parseHunkHeader parses `@@ -oldStart[,oldCount] +newStart[,newCount] @@[ context]`.
func parseHunkHeader(line string) (oldStart, oldCount, newStart, newCount int32, ctxText string, ok bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, 0, 0, "", false
	}
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, 0, 0, "", false
	}
	ranges := strings.Fields(rest[:end])
	if len(ranges) < 2 {
		return 0, 0, 0, 0, "", false
	}
	os, oc, ok1 := parseHunkRange(strings.TrimPrefix(ranges[0], "-"))
	ns, nc, ok2 := parseHunkRange(strings.TrimPrefix(ranges[1], "+"))
	if !ok1 || !ok2 {
		return 0, 0, 0, 0, "", false
	}
	ctxText = strings.TrimSpace(rest[end+3:])
	return os, oc, ns, nc, ctxText, true
}

func parseHunkRange(s string) (start, count int32, ok bool) {
	a, b, hasComma := strings.Cut(s, ",")
	sv, err := strconv.ParseInt(a, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	if !hasComma {
		return int32(sv), 1, true
	}
	cv, err := strconv.ParseInt(b, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	return int32(sv), int32(cv), true
}

// DetectLanguage maps a file path to a syntax-highlighter language identifier.
func DetectLanguage(path string) string {
	base := strings.ToLower(filepath.Base(path))
	switch base {
	case "makefile", "gnumakefile":
		return "makefile"
	case "dockerfile":
		return "dockerfile"
	case "go.mod", "go.sum":
		return "text"
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".go":
		return "go"
	case ".ts", ".mts", ".cts":
		return "ts"
	case ".tsx":
		return "tsx"
	case ".js", ".mjs", ".cjs":
		return "js"
	case ".jsx":
		return "jsx"
	case ".rs":
		return "rust"
	case ".py", ".pyi":
		return "python"
	case ".proto":
		return "proto"
	case ".sql":
		return "sql"
	case ".json", ".jsonc":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".css", ".scss":
		return "css"
	case ".html", ".htm":
		return "html"
	case ".md", ".mdx":
		return "markdown"
	case ".sh", ".bash", ".zsh":
		return "bash"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp":
		return "cpp"
	case ".nix":
		return "nix"
	default:
		return "text"
	}
}
