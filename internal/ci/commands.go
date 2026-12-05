package ci

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// WorkflowCommand represents a parsed `::command param=val::message` line from step output.
type WorkflowCommand struct {
	Name    string
	Params  map[string]string
	Message string
}

// ParseWorkflowCommand parses a GitHub Actions workflow command line.
func ParseWorkflowCommand(line, stopToken string) (WorkflowCommand, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "::") {
		return WorkflowCommand{}, false
	}
	rest := trimmed[2:]
	sep := strings.Index(rest, "::")
	if sep < 0 {
		return WorkflowCommand{}, false
	}
	header := rest[:sep]
	msg := unescapeData(rest[sep+2:])

	if stopToken != "" {
		if strings.TrimSpace(header) == stopToken {
			return WorkflowCommand{Name: "__resume-commands__"}, true
		}
		return WorkflowCommand{}, false
	}

	name := header
	params := map[string]string{}
	if sp := strings.IndexByte(header, ' '); sp >= 0 {
		name = strings.TrimSpace(header[:sp])
		paramStr := strings.TrimSpace(header[sp+1:])
		for _, pair := range strings.Split(paramStr, ",") {
			if eq := strings.IndexByte(pair, '='); eq > 0 {
				k := strings.TrimSpace(pair[:eq])
				v := unescapeProperty(strings.TrimSpace(pair[eq+1:]))
				params[k] = v
			}
		}
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return WorkflowCommand{}, false
	}
	return WorkflowCommand{Name: name, Params: params, Message: msg}, true
}

func unescapeData(s string) string {
	return strings.NewReplacer("%25", "%", "%0D", "\r", "%0A", "\n").Replace(s)
}

func unescapeProperty(s string) string {
	return strings.NewReplacer("%25", "%", "%0D", "\r", "%0A", "\n", "%3A", ":", "%2C", ",").Replace(s)
}

func parseIntParam(params map[string]string, keys ...string) int32 {
	for _, k := range keys {
		if v, ok := params[k]; ok && v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				return int32(n)
			}
		}
	}
	return 0
}

// SecretMasker redacts configured secrets and dynamically registered `::add-mask::` values.
type SecretMasker struct {
	mu      sync.RWMutex
	secrets []string
}

func NewSecretMasker(initial map[string]string) *SecretMasker {
	m := &SecretMasker{}
	for _, v := range initial {
		m.Add(v)
	}
	return m
}

func (m *SecretMasker) Add(val string) {
	if len(val) < 2 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, line := range strings.Split(val, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 2 {
			continue
		}
		for _, s := range m.secrets {
			if s == line {
				return
			}
		}
		m.secrets = append(m.secrets, line)
	}
}

func (m *SecretMasker) Mask(s string) string {
	if m == nil || s == "" {
		return s
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := s
	for _, sec := range m.secrets {
		if strings.Contains(out, sec) {
			out = strings.ReplaceAll(out, sec, "***")
		}
	}
	return out
}

// StepFiles holds the per-step GitHub Actions file-command paths (GITHUB_ENV, GITHUB_PATH, etc.).
type StepFiles struct {
	EnvFile     string
	PathFile    string
	OutputFile  string
	StateFile   string
	SummaryFile string
}

func CreateStepFiles(tempDir string, stepIdx int) (*StepFiles, error) {
	dir := filepath.Join(tempDir, fmt.Sprintf("step-%03d", stepIdx))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	sf := &StepFiles{
		EnvFile:     filepath.Join(dir, "github_env"),
		PathFile:    filepath.Join(dir, "github_path"),
		OutputFile:  filepath.Join(dir, "github_output"),
		StateFile:   filepath.Join(dir, "github_state"),
		SummaryFile: filepath.Join(dir, "github_step_summary"),
	}
	for _, p := range []string{sf.EnvFile, sf.PathFile, sf.OutputFile, sf.StateFile, sf.SummaryFile} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			return nil, err
		}
	}
	return sf, nil
}

// ParseKeyValueFile parses GitHub Actions file commands (`KEY=VAL` or `KEY<<EOF\n...\nEOF`).
func ParseKeyValueFile(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		if idx := strings.Index(line, "<<"); idx > 0 {
			eqIdx := strings.IndexByte(line, '=')
			if eqIdx < 0 || idx < eqIdx {
				key := line[:idx]
				delim := line[idx+2:]
				var lines []string
				for scanner.Scan() {
					l := strings.TrimRight(scanner.Text(), "\r")
					if l == delim {
						break
					}
					lines = append(lines, l)
				}
				out[key] = strings.Join(lines, "\n")
				continue
			}
		}
		if eqIdx := strings.IndexByte(line, '='); eqIdx > 0 {
			out[line[:eqIdx]] = line[eqIdx+1:]
		}
	}
	return out, scanner.Err()
}

func ParsePathFile(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}
