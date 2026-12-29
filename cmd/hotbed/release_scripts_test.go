package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveWorkerVersionScript(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not installed")
	}
	scriptPath := filepath.Join("..", "..", "scripts", "resolve-worker-version.sh")

	t.Run("parses ANSI-colored boxed Current Version ID from deploy log without calling cf", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "deploy.out")
		// Mimics `cf deploy` stderr box output with ANSI color codes and CRLF.
		deployOut := strings.Join([]string{
			"\x1b[36m│\x1b[0m  Uploaded hotbed-controller (10.92 sec)\r",
			"\x1b[36m│\x1b[0m  \x1b[2mCurrent Version ID:\x1b[0m \x1b[1m950f5277-6f8f-4454-b5c8-1ac225aea001\x1b[0m\r",
			"\x1b[32m◆\x1b[0m  Deploy complete\r",
		}, "\n")
		if err := os.WriteFile(logPath, []byte(deployOut), 0o600); err != nil {
			t.Fatal(err)
		}

		// Put a failing fake `cf` first on PATH to prove the deploy-log parser
		// succeeds without touching Cloudflare's eventually-consistent API.
		fakeBin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeBin, "cf"), []byte("#!/usr/bin/env bash\necho should-not-run >&2\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", scriptPath,
			"--worker", "hotbed-controller",
			"--tag", "build-1114",
			"--message", "build-1114 (383cae1aec633b8339059cd01ae71a15ae742966)",
			"--deploy-log", logPath,
		)
		cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("resolve-worker-version.sh failed: %v\n%s", err, out)
		}
		if got, want := strings.TrimSpace(string(out)), "950f5277-6f8f-4454-b5c8-1ac225aea001"; got != want {
			t.Fatalf("version_id = %q, want %q", got, want)
		}
	})

	t.Run("retries versions list until matching tag+message appears and never returns prior build", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "empty.out")
		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		countFile := filepath.Join(dir, "calls")
		fakeBin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeCF := `#!/usr/bin/env bash
set -euo pipefail
n=0
if [[ -f "` + countFile + `" ]]; then n="$(cat "` + countFile + `")"; fi
n=$((n + 1))
printf '%s' "$n" > "` + countFile + `"
if (( n == 1 )); then
  cat <<'JSON'
[
  {"id":"57ab4cc9-4ef0-43cc-8fa3-3c7fecbbb34a","annotations":{"workers/tag":"build-1113","workers/message":"build-1113 (oldsha)"}}
]
JSON
else
  cat <<'JSON'
[
  {"id":"11111111-1111-1111-1111-111111111111","annotations":{"workers/tag":"build-1114","workers/message":"build-1114 (wrongsha)"}},
  {"id":"950f5277-6f8f-4454-b5c8-1ac225aea001","annotations":{"workers/tag":"build-1114","workers/message":"build-1114 (383cae1aec633b8339059cd01ae71a15ae742966)"}},
  {"id":"57ab4cc9-4ef0-43cc-8fa3-3c7fecbbb34a","annotations":{"workers/tag":"build-1113","workers/message":"build-1113 (oldsha)"}}
]
JSON
fi
`
		if err := os.WriteFile(filepath.Join(fakeBin, "cf"), []byte(fakeCF), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", scriptPath,
			"--worker", "hotbed-controller",
			"--tag", "build-1114",
			"--message", "build-1114 (383cae1aec633b8339059cd01ae71a15ae742966)",
			"--deploy-log", logPath,
			"--attempts", "3",
			"--retry-delay", "0",
		)
		cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("resolve-worker-version.sh failed: %v\n%s", err, out)
		}
		if got, want := strings.TrimSpace(string(out)), "950f5277-6f8f-4454-b5c8-1ac225aea001"; got != want {
			t.Fatalf("version_id = %q, want %q", got, want)
		}
	})

	t.Run("fails hard when target build is absent instead of falling back to older build", func(t *testing.T) {
		dir := t.TempDir()
		fakeBin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeCF := `#!/usr/bin/env bash
cat <<'JSON'
[
  {"id":"57ab4cc9-4ef0-43cc-8fa3-3c7fecbbb34a","annotations":{"workers/tag":"build-1113","workers/message":"build-1113 (oldsha)"}}
]
JSON
`
		if err := os.WriteFile(filepath.Join(fakeBin, "cf"), []byte(fakeCF), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("bash", scriptPath,
			"--worker", "hotbed-controller",
			"--tag", "build-1114",
			"--message", "build-1114 (383cae1aec633b8339059cd01ae71a15ae742966)",
			"--attempts", "2",
			"--retry-delay", "0",
		)
		cmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected failure when build-1114 is absent, got %q", out)
		}
		if strings.Contains(string(out), "57ab4cc9-4ef0-43cc-8fa3-3c7fecbbb34a") {
			t.Fatalf("must never return prior build version_id, got %q", out)
		}
	})

	t.Run("release-local.sh and build.yml capture cf deploy 2>&1 and never fall back to deployments[0]", func(t *testing.T) {
		for _, rel := range []string{
			filepath.Join("..", "..", "scripts", "release-local.sh"),
			filepath.Join("..", "..", ".github", "workflows", "build.yml"),
		} {
			raw, err := os.ReadFile(rel)
			if err != nil {
				t.Fatal(err)
			}
			src := string(raw)
			if !strings.Contains(src, "resolve-worker-version.sh") {
				t.Fatalf("%s must use scripts/resolve-worker-version.sh", rel)
			}
			if !strings.Contains(src, `2>&1 | tee "$DEPLOY_OUT"`) {
				t.Fatalf("%s must capture cf deploy stderr with 2>&1 | tee \"$DEPLOY_OUT\"", rel)
			}
			if strings.Contains(src, ".deployments[0].versions[0].version_id") {
				t.Fatalf("%s must not fall back to eventually-consistent deployments[0]", rel)
			}
		}
	})
}
