package worker

import (
	"crypto/rand"
	"encoding/base32"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/shell"
)

const (
	// MaxCommandDescriptionLen is the maximum rune length of a command's short
	// text description.
	MaxCommandDescriptionLen = 120
	// MaxUndescribedCommandLen is the maximum rune length of a simple single
	// command line (shell.Join(args)) that may run without --description (-d).
	MaxUndescribedCommandLen = 60
	// MaxUndescribedShellCommandLen is the stricter maximum rune length for
	// shell-wrapper commands (sh -c / bash -c / zsh -c) without --description.
	MaxUndescribedShellCommandLen = 20
	// MaxCommandSlugLen is the maximum length of the slug prefix derived from a
	// command's description before the random suffix.
	MaxCommandSlugLen = 16
	// commandSlugMinWordCut is the earliest position where a slug longer than
	// MaxCommandSlugLen will prefer cutting at a hyphen word boundary.
	commandSlugMinWordCut = 8
	// commandSlugSuffixLen is the number of random lowercase base32 characters
	// appended to a slugified command ID (20 bits of entropy).
	commandSlugSuffixLen = 4
)

// validIDRe permits safe single-component identifiers for workspaces and
// commands: ASCII alphanumeric start, followed by up to 127 ASCII letters,
// digits, hyphens, or underscores (no empty string, slashes, dots,
// whitespace, control characters, or shell metacharacters).
var validIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validateID(id string) error {
	if !validIDRe.MatchString(id) {
		return api.Errorf(api.CodeInvalidArgs, "invalid ID %q: must start with an ASCII letter or digit and contain only letters, digits, '-' or '_'", id)
	}
	return nil
}

// CommandLineLen returns the displayed rune length of a command's argv as
// stored in Command.Argv (shell.Join).
func CommandLineLen(args []string) int {
	return utf8.RuneCountInString(shell.Join(args))
}

// IsShellWrapperCommand reports whether args invokes a shell with `-c` (e.g.
// `sh -c '...'`, `bash -c '...'`, `/bin/bash -eo pipefail -c '...'`).
func IsShellWrapperCommand(args []string) bool {
	if len(args) < 3 {
		return false
	}
	exe := args[0]
	if idx := strings.LastIndexByte(exe, '/'); idx >= 0 {
		exe = exe[idx+1:]
	}
	switch exe {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
	default:
		return false
	}
	for i := 1; i < len(args)-1; i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "-c" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c')) {
			return true
		}
		if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+") {
			// `-o pipefail` / `-euo pipefail` takes the next token as its option value.
			if !strings.HasPrefix(a, "--") && strings.HasSuffix(a, "o") {
				i++
			}
			continue
		}
		break
	}
	return false
}

// NeedsCommandDescription reports whether an attached command with no -d
// requires --description, along with the applicable character limit and actual
// command line rune length. Shell wrapper scripts (`sh -c` / `bash -c`) use
// MaxUndescribedShellCommandLen (20); direct single commands use
// MaxUndescribedCommandLen (60).
func NeedsCommandDescription(args []string) (needed bool, limit, length int) {
	length = CommandLineLen(args)
	limit = MaxUndescribedCommandLen
	if IsShellWrapperCommand(args) {
		limit = MaxUndescribedShellCommandLen
	}
	return length > limit, limit, length
}

// ValidateDescription trims and validates a command's optional short text
// description. Empty (or whitespace-only) input returns ("", nil); callers that
// require a description (such as detached/long-running commands or commands
// longer than MaxUndescribedCommandLen) reject empty strings themselves.
func ValidateDescription(raw string) (string, error) {
	desc := strings.TrimSpace(raw)
	if desc == "" {
		return "", nil
	}
	if strings.ContainsAny(desc, "\r\n") {
		return "", api.Errorf(api.CodeInvalidArgs, "--description must be a single line")
	}
	if n := utf8.RuneCountInString(desc); n > MaxCommandDescriptionLen {
		return "", api.Errorf(api.CodeInvalidArgs, "--description is %d characters (max %d): keep it short", n, MaxCommandDescriptionLen)
	}
	if CommandSlug(desc) == "" {
		return "", api.Errorf(api.CodeInvalidArgs, "--description %q has no letters or digits to build a command ID slug from", desc)
	}
	return desc, nil
}

// CommandSlug converts a command description into a lowercase ASCII hyphenated
// slug suitable for use as a command ID prefix (at most MaxCommandSlugLen chars).
func CommandSlug(desc string) string {
	var b strings.Builder
	b.Grow(len(desc))
	prevDash := true
	for _, r := range desc {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteByte(byte(r + ('a' - 'A')))
			prevDash = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteByte(byte(r))
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > MaxCommandSlugLen {
		cut := slug[:MaxCommandSlugLen]
		if idx := strings.LastIndexByte(cut, '-'); idx >= commandSlugMinWordCut {
			cut = cut[:idx]
		}
		slug = strings.TrimRight(cut, "-")
	}
	return slug
}

func randomBase32(n int) string {
	// 5 bits per base32 char; allocate enough bytes for n chars.
	b := make([]byte, (n*5+7)/8)
	_, _ = rand.Read(b)
	return strings.ToLower(base32.StdEncoding.EncodeToString(b))[:n]
}

// NewCommandID generates a unique command ID. When desc produces a non-empty
// slug, the ID is "<slug>-<4 random base32 chars>"; otherwise it falls back to
// 10 random lowercase base32 characters.
func NewCommandID(desc string) string {
	if slug := CommandSlug(desc); slug != "" {
		return slug + "-" + randomBase32(commandSlugSuffixLen)
	}
	return newID()
}
