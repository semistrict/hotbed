package ci

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCIWorkerBazelCache(t *testing.T) {
	const workflow = `
name: Cache
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: |
          if [ "$EXPECT" = off ]; then
            test ! -e "$HOME/.bazelrc"
          else
            cat "$HOME/.bazelrc"
            grep -F -- "$EXPECT" "$HOME/.bazelrc"
          fi
`
	const token = "private-command-id"
	const endpoint = "http://127.0.0.1:8982/v1/progress/" + token + "/cache"
	for _, tc := range []struct{ url, existing, want string }{
		{"", "", "off"},
		{endpoint, "", "--remote_cache=" + endpoint},
		{endpoint, "", "--experimental_remote_cache_eviction_retries=5"},
		{endpoint, "build --jobs=4\n", "--jobs=4"},
	} {
		t.Setenv("HOTBED_CI_CACHE_URL", tc.url)
		home := t.TempDir()
		if tc.existing != "" {
			if err := os.WriteFile(filepath.Join(home, ".bazelrc"), []byte(tc.existing), 0600); err != nil {
				t.Fatal(err)
			}
		}
		var log bytes.Buffer
		res := ExecuteJob(context.Background(), JobSpec{WorkflowYAML: workflow, JobKey: "test", WorkDir: t.TempDir(), ExtraEnv: map[string]string{"HOME": home, "EXPECT": tc.want}}, &log, &log)
		if res.Conclusion != "success" || strings.Contains(log.String(), token) {
			t.Fatalf("%+v: %+v %s", tc, res, log.String())
		}
	}
}
