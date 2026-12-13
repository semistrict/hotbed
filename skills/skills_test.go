package skills

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/apicmd"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1cli"
	"github.com/semistrict/hotbed/internal/skillspec"
)

func TestGeneratedCommandsReferenceIsUpToDate(t *testing.T) {
	s, err := apicmd.Load(hotbedv1cli.Descriptors)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := s.HostedCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("../cf-controller/src/gen/mcp-tools.json"); err != nil || !bytes.Equal(catalog, got) {
		t.Fatal("hosted MCP tools are out of date with hotbed.proto; run go generate ./skills")
	}
	want := apicmd.RenderCommandReference(s.Schema)
	got, err := Get("hotbed/references/commands.md")
	if err != nil {
		t.Fatalf("missing generated reference: %v (run `go generate ./skills`)", err)
	}
	if got != want {
		t.Fatalf("skills/hotbed/references/commands.md is out of date with hotbed.proto; run `go generate ./skills`")
	}
}

var mdLink = regexp.MustCompile(`\]\(([^)]+)\)`)

func TestSkillInternalLinksResolve(t *testing.T) {
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".md") {
			return err
		}
		b, err := fs.ReadFile(files, p)
		if err != nil {
			return err
		}
		dir := path.Dir(p)
		for _, m := range mdLink.FindAllStringSubmatch(string(b), -1) {
			target := m[1]
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "#") {
				continue
			}
			filePart, _, _ := strings.Cut(target, "#")
			if filePart == "" {
				continue
			}
			resolved := path.Clean(path.Join(dir, filePart))
			if _, err := fs.Stat(files, resolved); err != nil {
				t.Errorf("%s: broken link %q (resolved to %s)", p, target, resolved)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Agents working on hotbed find its skills through .claude/skills, so every
// skill here needs its link there, and each one's front matter names it.
func TestEverySkillIsLinkedAndNamed(t *testing.T) {
	list, err := List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 2 {
		t.Fatalf("List() = %d skills, want hotbed's core skill and its siblings", len(list))
	}
	for _, s := range list {
		target, err := os.Readlink(filepath.Join("..", ".claude", "skills", s.Name))
		if err != nil || target != "../../skills/"+s.Name {
			t.Errorf(".claude/skills/%s links to %q (%v), want ../../skills/%s", s.Name, target, err, s.Name)
		}
		doc, err := Get(s.Name)
		if err != nil {
			t.Fatal(err)
		}
		fm, _, err := skillspec.ParseFrontmatter([]byte(doc))
		if err != nil {
			t.Errorf("skills/%s/SKILL.md is unreadable over MCP: %v", s.Name, err)
			continue
		}
		if fm["name"] != s.Name || fm["description"] != s.Description {
			t.Errorf("skills/%s/SKILL.md has different MCP and CLI metadata", s.Name)
		}
		if s.Description == "" || len(s.Description) > 1024 {
			t.Errorf("skills/%s/SKILL.md description is %d characters, want 1..1024", s.Name, len(s.Description))
		}
	}
}
