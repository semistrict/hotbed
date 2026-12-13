package ci

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestMergeGroupCheckout(t *testing.T) {
	origin, base, main := makeTestGitRepo(t)
	for _, conflict := range []bool{false, true} {
		name := "combined"
		if conflict {
			name = "conflict"
		}
		t.Run(name, func(t *testing.T) {
			local := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", local, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git("clone", "-q", origin, ".")
			git("checkout", "-b", "feature", base)
			file := "feature.txt"
			if conflict {
				file = "version.txt"
			}
			if err := os.WriteFile(filepath.Join(local, file), []byte("feature\n"), 0644); err != nil {
				t.Fatal(err)
			}
			git("add", file)
			git("commit", "-qm", "feature")
			feature := git("rev-parse", "HEAD")
			git("bundle", "create", "feature.bundle", "HEAD", "^"+base)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer feature-token" {
					t.Error("wrong bundle authorization")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				http.ServeFile(w, r, filepath.Join(local, "feature.bundle"))
			}))
			defer srv.Close()
			work := t.TempDir()
			spec := JobSpec{
				JobKey: "check", JobID: "a/check", SHA: main, RepoURL: origin, WorkDir: work,
				merge: &pb.CIMergeSpec{
					Group: &pb.CIMergeGroup{BaseSha: base, Members: []*pb.CIMergeGroup_Member{
						{JobId: "a/check", Sha: main}, {JobId: "b/check", Sha: feature},
					}},
					Bundles: map[string]*pb.CIMergeSpec_Bundle{"b/check": {Url: srv.URL, Token: "feature-token"}},
				},
				WorkflowYAML: `name: merge
env:
  BUILD_COMMIT: ${{ github.sha }}
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - run: |
          touch executed
          test "$(cat version.txt)" = v2
          test "$(cat feature.txt)" = feature
          test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
          test "$BUILD_COMMIT" = "$GITHUB_SHA"
`,
			}
			if conflict {
				// Another conflicting head must not require another VM just to discover it.
				if err := os.WriteFile(filepath.Join(local, file), []byte("other\n"), 0644); err != nil {
					t.Fatal(err)
				}
				git("commit", "-qam", "another conflict")
				git("push", "-q", "origin", "HEAD:refs/heads/another")
				spec.merge.Group.Members = append(spec.merge.Group.Members, &pb.CIMergeGroup_Member{JobId: "c/check", Sha: git("rev-parse", "HEAD")})
			}
			var stdout, stderr bytes.Buffer
			res := ExecuteJob(context.Background(), spec, &stdout, &stderr)
			if conflict {
				if got := res.MergeConflict.GetMembers(); len(got) != 2 || got[0].Sha != feature || got[0].JobId != "b/check" || got[1].JobId != "c/check" {
					t.Fatalf("missing conflicting member: %v", res.MergeConflict)
				}
				if _, err := os.Stat(filepath.Join(work, "executed")); !os.IsNotExist(err) || res.Conclusion != "failure" || !strings.Contains(res.ErrorMsg, "CONFLICT") {
					t.Fatalf("expected conflict before steps: %+v, %s", res, stdout.String())
				}
				return
			}
			if res.Conclusion != "success" || res.SHA == main || res.SHA == feature || res.SHA == "" {
				t.Fatalf("expected merged checkout: %+v, %s %s", res, stdout.String(), stderr.String())
			}
			for _, sha := range []string{main, feature} {
				if out, err := runGit(context.Background(), work, "merge-base", "--is-ancestor", sha, res.SHA); err != nil {
					t.Fatalf("missing %s: %v %s", sha, err, out)
				}
			}
		})
	}
}
