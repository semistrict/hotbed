// Package workenv loads workspace-wide environment variables written by
// repository setup steps into /work/.hotbed/env and /work/.hotbed/env.d/*.env
// so every `hotbed run` command and `hotbed shell` inherits them without
// repeating `export KEY=VALUE` on every invocation.
package workenv

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// EnvFileRel is the single workspace-wide env file below /work.
	EnvFileRel = ".hotbed/env"
	// EnvDirRel is the drop-in directory of *.env files below /work, loaded in
	// lexical order after EnvFileRel so independent setup steps can each write
	// their own file (e.g. 20-kernel.env) without clobbering one another.
	EnvDirRel = ".hotbed/env.d"

	maxEnvFileBytes = 64 << 10
	maxEnvFiles     = 64
)

// Entry is one parsed KEY=VALUE pair from a workspace env file.
type Entry struct {
	Key   string
	Value string
}

// protectedKeys are Hotbed-internal runtime variables that workspace env files
// must not overwrite.
var protectedKeys = map[string]bool{
	"HOTBED_WORKSPACE":    true,
	"HOTBED_COMMAND":      true,
	"HOTBED_SESSION":      true,
	"HOTBED_PROGRESS_URL": true,
	"HOTBED_CI_CACHE_URL": true,
	"HOTBED_FALSIM_URL":   true,
	"HOTBED_MEMORY_BYTES": true,
	"HOTBED_BENCH":        true,
	"XDG_RUNTIME_DIR":     true,
}

// Load reads /work/.hotbed/env and /work/.hotbed/env.d/*.env under workDir.
// Missing or unreadable files are ignored silently so broken or absent env
// files never prevent commands from starting.
func Load(workDir string) []Entry {
	if workDir == "" {
		return nil
	}
	var out []Entry
	if data, err := readBounded(filepath.Join(workDir, EnvFileRel)); err == nil {
		out = append(out, Parse(string(data))...)
	}
	envDir := filepath.Join(workDir, EnvDirRel)
	dirEntries, err := os.ReadDir(envDir)
	if err != nil {
		return out
	}
	var names []string
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".env") {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) > maxEnvFiles {
		names = names[:maxEnvFiles]
	}
	for _, name := range names {
		if data, err := readBounded(filepath.Join(envDir, name)); err == nil {
			out = append(out, Parse(string(data))...)
		}
	}
	return out
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxEnvFileBytes {
		return nil, os.ErrInvalid
	}
	return os.ReadFile(path)
}

// Parse parses KEY=VALUE lines (ignoring blank lines and `#` comments,
// stripping optional leading `export `, and unquoting matching single or double
// quotes). Invalid lines are skipped.
func Parse(text string) []Entry {
	var out []Entry
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(line, "export\t"); ok {
			line = strings.TrimSpace(rest)
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if !validKey(k) || protectedKeys[k] {
			continue
		}
		v = parseValue(strings.TrimSpace(v))
		out = append(out, Entry{Key: k, Value: v})
	}
	return out
}

func validKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func parseValue(v string) string {
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1]
	}
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		inner := v[1 : len(v)-1]
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				next := inner[i+1]
				switch next {
				case '"', '\\', '$':
					b.WriteByte(next)
					i++
					continue
				case 'n':
					b.WriteByte('\n')
					i++
					continue
				case 't':
					b.WriteByte('\t')
					i++
					continue
				}
			}
			b.WriteByte(inner[i])
		}
		return b.String()
	}
	// Strip inline `# comment` only when preceded by whitespace on unquoted values.
	for i := 1; i < len(v); i++ {
		if v[i] == '#' && (v[i-1] == ' ' || v[i-1] == '\t') {
			return strings.TrimSpace(v[:i])
		}
	}
	return v
}

// Merge applies entries from Load(workDir) into env with precedence:
//
//	base defaults (env) < workspace env files < caller overrides (overrideKeys)
//
// When a workspace env entry sets PATH, `$PATH` and `${PATH}` expand against
// the current PATH in env so setup steps can prepend or append PATH entries
// cleanly (e.g. `PATH=/opt/nix/bin:$PATH`).
func Merge(env []string, entries []Entry, overrideKeys map[string]bool) []string {
	if len(entries) == 0 {
		return env
	}
	// Build a lookup of existing values and last index per key.
	out := slices.Clone(env)
	indexOf := make(map[string]int, len(out))
	valOf := make(map[string]string, len(out))
	for i, kv := range out {
		if k, v, ok := strings.Cut(kv, "="); ok {
			indexOf[k] = i
			valOf[k] = v
		}
	}
	for _, e := range entries {
		if overrideKeys[e.Key] || protectedKeys[e.Key] {
			continue
		}
		val := e.Value
		if e.Key == "PATH" {
			curPath := valOf["PATH"]
			val = strings.ReplaceAll(val, "${PATH}", curPath)
			val = strings.ReplaceAll(val, "$PATH", curPath)
		}
		kv := e.Key + "=" + val
		if idx, ok := indexOf[e.Key]; ok {
			out[idx] = kv
		} else {
			indexOf[e.Key] = len(out)
			out = append(out, kv)
		}
		valOf[e.Key] = val
	}
	return out
}

// MergeDefaults applies entries from Load(workDir) into env without
// overwriting keys already present in env (such as caller `--env` flags or
// Hotbed built-in runtime variables), EXCEPT `PATH` where `$PATH` / `${PATH}`
// is expanded against the existing PATH value so setup steps can prepend or
// append tool directories (e.g. `PATH=/nix/var/nix/profiles/default/bin:$PATH`).
func MergeDefaults(env []string, entries []Entry) []string {
	if len(entries) == 0 {
		return env
	}
	existing := Keys(env)
	delete(existing, "PATH")
	return Merge(env, entries, existing)
}

// Keys extracts the set of variable names from a KEY=VALUE slice.
func Keys(env []string) map[string]bool {
	if len(env) == 0 {
		return nil
	}
	m := make(map[string]bool, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
			m[k] = true
		}
	}
	return m
}
