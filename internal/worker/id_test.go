package worker

import (
	"regexp"
	"strings"
	"testing"
)

func TestCommandSlug(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"!!!", ""},
		{"Run Integration Tests!", "run-integration-tests"},
		{"  Vite   Dev   Server (port 5173)  ", "vite-dev-server-port-5173"},
		{"cargo_nextest/full", "cargo-nextest-full"},
		// Long description cuts at word boundary <= 40 chars.
		{
			"run full end-to-end integration test suite across all packages",
			"run-full-end-to-end-integration-test",
		},
		// Single very long token hard-cuts at 40 chars.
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
	slugRe := regexp.MustCompile(`^vite-dev-server-[a-z2-7]{6}$`)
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
