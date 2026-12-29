package workenv

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseAndMerge(t *testing.T) {
	text := `
# comment line
FALSIM_KERNEL=/work/kernel
export FALSIM_INITRD="/work/initrd"
QUOTED='a b # not a comment'
INLINE=hello # trailing comment
PATH=/opt/nix/bin:$PATH
HOTBED_WORKSPACE=evil-override
123BAD=nope
NO_EQUALS
`
	entries := Parse(text)
	want := []Entry{
		{Key: "FALSIM_KERNEL", Value: "/work/kernel"},
		{Key: "FALSIM_INITRD", Value: "/work/initrd"},
		{Key: "QUOTED", Value: "a b # not a comment"},
		{Key: "INLINE", Value: "hello"},
		{Key: "PATH", Value: "/opt/nix/bin:$PATH"},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("Parse = %+v, want %+v", entries, want)
	}

	base := []string{
		"PATH=/usr/bin:/bin",
		"FALSIM_KERNEL=/override/kernel",
		"HOTBED_WORKSPACE=ws-1",
	}
	merged := Merge(base, entries, Keys([]string{"FALSIM_KERNEL=/override/kernel"}))
	wantMerged := []string{
		"PATH=/opt/nix/bin:/usr/bin:/bin",
		"FALSIM_KERNEL=/override/kernel",
		"HOTBED_WORKSPACE=ws-1",
		"FALSIM_INITRD=/work/initrd",
		"QUOTED=a b # not a comment",
		"INLINE=hello",
	}
	if !slices.Equal(merged, wantMerged) {
		t.Fatalf("Merge = %v, want %v", merged, wantMerged)
	}
}

func TestLoadOrder(t *testing.T) {
	workDir := t.TempDir()
	envDir := filepath.Join(workDir, EnvDirRel)
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, EnvFileRel), []byte("A=from-base\nB=from-base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "10-first.env"), []byte("B=from-10\nC=from-10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, "20-second.env"), []byte("C=from-20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-.env and hidden files must be ignored.
	if err := os.WriteFile(filepath.Join(envDir, "README.md"), []byte("A=bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envDir, ".hidden.env"), []byte("A=bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	merged := Merge(nil, Load(workDir), nil)
	want := []string{"A=from-base", "B=from-10", "C=from-20"}
	if !slices.Equal(merged, want) {
		t.Fatalf("Load+Merge = %v, want %v", merged, want)
	}
}
