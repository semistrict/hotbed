package worker

import (
	"regexp"
	"strings"
	"testing"
)

func TestCommandSlug(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"!!!", ""},
		{"Run Tests!", "run-tests"},
		{"Run Integration Tests!", "run-integration"},
		{"  Vite   Dev   Server (port 5173)  ", "vite-dev-server"},
		{"cargo_nextest/full", "cargo-nextest"},
		// Long description cuts at word boundary <= 16 chars.
		{
			"run full end-to-end integration test suite across all packages",
			"run-full-end-to",
		},
		// Single very long token hard-cuts at 16 chars.
		{
			strings.Repeat("a", 60),
			strings.Repeat("a", MaxCommandSlugLen),
		},
	}
	for _, tc := range cases {
		if got := CommandSlug(tc.in); got != tc.want {
			t.Errorf("CommandSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateDescription(t *testing.T) {
	t.Parallel()
	got, err := ValidateDescription("  run tests  ")
	if err != nil || got != "run tests" {
		t.Fatalf("ValidateDescription trimmed = (%q, %v), want (%q, nil)", got, err, "run tests")
	}
	if got, err := ValidateDescription("   "); err != nil || got != "" {
		t.Fatalf("ValidateDescription blank = (%q, %v), want (\"\", nil)", got, err)
	}
	for _, bad := range []string{"a\nb", "a\rb", "!!!", strings.Repeat("x", MaxCommandDescriptionLen+1)} {
		if _, err := ValidateDescription(bad); err == nil {
			t.Errorf("ValidateDescription(%q) = nil, want error", bad)
		}
	}
}

func TestNewCommandID(t *testing.T) {
	t.Parallel()
	slugRe := regexp.MustCompile(`^vite-dev-server-[a-z2-7]{4}$`)
	id := NewCommandID("Vite Dev Server")
	if !slugRe.MatchString(id) {
		t.Fatalf("NewCommandID(desc) = %q, want match %s", id, slugRe)
	}
	if err := validateID(id); err != nil {
		t.Fatalf("validateID(%q) = %v, want nil", id, err)
	}
	plainRe := regexp.MustCompile(`^[a-z2-7]{10}$`)
	plain := NewCommandID("")
	if !plainRe.MatchString(plain) {
		t.Fatalf("NewCommandID(\"\") = %q, want match %s", plain, plainRe)
	}
}

func TestCommandLineLen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"true"}, 4},
		{[]string{"cargo", "test", "--release"}, 20},
		{[]string{"echo", "1234567890123456"}, 21},
		{[]string{"sh", "-c", "echo ok"}, 15},          // sh -c 'echo ok'
		{[]string{"sh", "-c", "echo hello world"}, 24}, // sh -c 'echo hello world'
		{[]string{"echo", strings.Repeat("é", 15)}, 22}, // echo 'éé...é' (quotes + 15 runes)
	}
	for _, tc := range cases {
		if got := CommandLineLen(tc.args); got != tc.want {
			t.Errorf("CommandLineLen(%q) = %d, want %d", tc.args, got, tc.want)
		}
	}
}

func TestNeedsCommandDescription(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args      []string
		wantNeed  bool
		wantLimit int
	}{
		{[]string{"vp", "fmt", "--check", "AGENTS.md"}, false, MaxUndescribedCommandLen},
		{[]string{"echo", strings.Repeat("a", 55)}, false, MaxUndescribedCommandLen}, // 60 chars
		{[]string{"echo", strings.Repeat("a", 56)}, true, MaxUndescribedCommandLen},  // 61 chars
		{[]string{"sh", "-c", "echo ok"}, false, MaxUndescribedShellCommandLen},      // 15 chars
		{[]string{"sh", "-c", "echo hello world"}, true, MaxUndescribedShellCommandLen},
		{[]string{"/bin/bash", "-euo", "pipefail", "-c", "echo hi"}, true, MaxUndescribedShellCommandLen},
	}
	for _, tc := range cases {
		gotNeed, gotLimit, _ := NeedsCommandDescription(tc.args)
		if gotNeed != tc.wantNeed || gotLimit != tc.wantLimit {
			t.Errorf("NeedsCommandDescription(%q) = (%v, %d), want (%v, %d)", tc.args, gotNeed, gotLimit, tc.wantNeed, tc.wantLimit)
		}
	}
}
