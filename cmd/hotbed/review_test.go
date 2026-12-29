package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
)

// reviewed is a checkout to review, and the commits in it: work's head
// over main's, which origin/HEAD names.
type reviewed struct {
	dir, main, head string
}

// reviewCluster is questionCluster (brave-otter asks for reviews,
// calm-heron reviews) in a checkout with one commit of work on main, and the
// user's own review client: the cockpit's calls.
func reviewCluster(t *testing.T) (*cluster, hotbedv1connect.ReviewServiceClient, reviewed) {
	t.Helper()
	c, _ := questionCluster(t)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "a.go"), "package a\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-qm", "main")
	main := gitIn(t, dir, "rev-parse", "HEAD")
	gitIn(t, dir, "remote", "add", "origin", "git@example.invalid:o/app.git")
	gitIn(t, dir, "update-ref", "refs/remotes/origin/main", main)
	gitIn(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	gitIn(t, dir, "checkout", "-qb", "work")
	write(t, filepath.Join(dir, "a.go"), "package a\n\nfunc A() {}\n")
	gitIn(t, dir, "commit", "-qam", "work")
	c.chdir(dir)
	addr, err := c.cli.controller()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := api.Dial(addr, api.DefaultPort, c.cli.http)
	if err != nil {
		t.Fatal(err)
	}
	return c, hotbedv1connect.NewReviewServiceClient(conn), reviewed{dir: dir, main: main, head: gitIn(t, dir, "rev-parse", "HEAD")}
}

// twoFindings is ReportFindings' JSON, the first with locations besides.
const twoFindings = `{"findings": [
  {"file": "a.go", "line": 3, "short_summary": "A ignores its error", "summary": "A drops the error from B.",
   "failure_scenario": "B fails: A returns nil", "category": "correctness", "severity": "important", "verdict": "CONFIRMED",
   "locations": [{"path": "b.go", "start_line": 10, "end_line": 12, "excerpt": "if err != nil {\n\treturn nil\n}"}]},
  {"summary": "The package has no doc comment.", "category": "docs", "severity": "nit"}
]}`

func (c *cluster) review(id int32) *pb.Review {
	c.t.Helper()
	r := &pb.Review{}
	c.ok(r, "review", "show", fmt.Sprint(id))
	return r
}

func reviewWhats(r *pb.Review) []string {
	var out []string
	for _, e := range r.Events {
		who := e.By.Session
		if who == "" {
			who = "user"
		}
		w := e.What + " by " + who
		if e.FindingId != 0 {
			w = fmt.Sprintf("%s %d by %s", e.What, e.FindingId, who)
		}
		out = append(out, w)
	}
	return out
}

// hotbedAsync runs the CLI in the background and hands back its envelope's
// data decoded into m, or its failure: a failing call in a goroutine must
// fail the test, not leave it waiting.
func (c *cluster) hotbedAsync(m proto.Message, args ...string) <-chan error {
	done := make(chan error, 1)
	go func() {
		code, stdout, _ := c.hotbed(append([]string{"--json"}, args...)...)
		var out output
		switch err := json.Unmarshal([]byte(stdout), &out); {
		case err != nil || code != 0 || !out.OK:
			done <- fmt.Errorf("hotbed %v: exit %d, %s", args, code, stdout)
		default:
			done <- protojson.Unmarshal(out.Data, m)
		}
	}()
	return done
}

// A review goes from request to findings to decisions and the user's
// responses, each step kept with the session and exact model that took it.
func TestReviewRoundTrip(t *testing.T) {
	t.Parallel()
	c, user, v := reviewCluster(t)
	// Requesting a review without an implementer model (and on a session with none) is refused.
	if _, e := c.fails("review", "request", "-s", "brave-otter", "--title", "No model"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "no implementer model") {
		t.Errorf("request without model = %v, want INVALID_ARGS naming no implementer model", e)
	}
	r := &pb.Review{}
	c.ok(r, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Add A", "--instructions", "look for dropped errors")
	if r.Id != 1 || r.State != pb.ReviewState_REVIEW_STATE_REQUESTED || r.Project != "test" || r.Repo != "example.invalid/o/app" ||
		r.Base != v.main || r.Head != v.head || r.Branch != "work" || r.SnapshotOf != "" ||
		r.Requested.Session != "brave-otter" || r.ImplementerModel != "gemini-4-neon" || r.Implementer.GetModel() != "gemini-4-neon" ||
		r.Implementer.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT || r.Instructions != "look for dropped errors" {
		t.Fatalf("requested review = %v", r)
	}
	if pinned := gitIn(t, v.dir, "rev-parse", "refs/hotbed/reviews/"+v.head); pinned != v.head {
		t.Errorf("refs/hotbed/reviews/%s = %s", v.head, pinned)
	}
	if evs := c.events("brave-otter"); len(evs) != 0 {
		t.Fatalf("requesting a review emitted events to its requester: %v", evs)
	}

	// Findings before a start are refused, with a start that works.
	if _, e := c.failsIn(twoFindings, "review", "findings", "1", "-s", "calm-heron"); e.Code != api.CodeConflict || !strings.Contains(e.Suggestion, "hotbed review start 1 --model") {
		t.Errorf("findings before a start = %v, want CONFLICT suggesting a start with --model", e)
	}
	// A start names the exact model reviewing: the review keeps it (board 7788).
	for _, model := range []string{"", "  "} {
		if _, e := c.fails("review", "start", "1", "-s", "calm-heron", "--model", model); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "names no model") {
			t.Errorf("start with model %q = %v, want INVALID_ARGS naming no model", model, e)
		}
	}
	if code, _, stderr := c.hotbed("review", "start", "1", "-s", "calm-heron"); code == 0 || !strings.Contains(stderr, "--model") {
		t.Errorf("start without --model: exit %d, stderr %q; want it refused for want of --model", code, stderr)
	}
	c.ok(r, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	c.ok(r, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5") // again: a no-op
	if r.State != pb.ReviewState_REVIEW_STATE_IN_PROGRESS || r.Started.Session != "calm-heron" || r.Model != "claude-opus-5-5" || len(r.Reviewers) != 1 {
		t.Fatalf("started review = %v", r)
	}
	c.ok(r, "review", "show", "1")
	if r.Model != "claude-opus-5-5" || r.ImplementerModel != "gemini-4-neon" {
		t.Errorf("review show 1: model=%q impl=%q", r.Model, r.ImplementerModel)
	}
	if code, stdout, stderr := c.hotbed("review", "ls", "-s", "brave-otter"); code != 0 || !strings.Contains(stdout, "claude-opus-5-5") || !strings.Contains(stdout, "gemini-4-neon") {
		t.Errorf("review ls: exit %d, stdout %q (stderr %q); want both implementer and reviewer models", code, stdout, stderr)
	}
	if _, e := c.failsIn(twoFindings, "review", "findings", "1", "-s", "brave-otter"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "calm-heron's to review") {
		t.Errorf("findings from another session = %v, want CONFLICT", e)
	}

	found := &pb.AddFindingsResponse{}
	c.okIn(twoFindings, found, "review", "findings", "1", "-s", "calm-heron")
	if len(found.Findings) != 2 {
		t.Fatalf("findings = %v", found)
	}
	f := found.Findings[0]
	if f.Id != 1 || f.ReviewerId != 1 || f.Title != "A ignores its error" || f.Severity != pb.FindingSeverity_FINDING_SEVERITY_IMPORTANT || f.Verdict != pb.FindingVerdict_FINDING_VERDICT_CONFIRMED ||
		len(f.Locations) != 2 || f.Locations[0].Path != "a.go" || f.Locations[0].StartLine != 3 || f.Locations[1].Path != "b.go" || f.Locations[1].EndLine != 12 ||
		f.Decision != pb.FindingDecision_FINDING_DECISION_OPEN || f.Found.Session != "calm-heron" || f.Found.Model != "claude-opus-5-5" {
		t.Errorf("finding 1 = %v", f)
	}
	if n := found.Findings[1]; n.Title != "The package has no doc comment." || len(n.Locations) != 0 || n.Severity != pb.FindingSeverity_FINDING_SEVERITY_NIT {
		t.Errorf("finding 2, with no location = %v", n)
	}

	// The requester polls; the reviewer finishes.
	ev := &pb.SessionEvents{}
	done := c.hotbedAsync(ev, "poll", "-s", "brave-otter")
	start := time.Now()
	c.ok(nil, "review", "finish", "1", "-s", "calm-heron", "--summary", "One dropped error.\nOne nit.")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("the poll took %v: the end did not wake it", took)
	}
	if len(ev.Events) != 1 || ev.Events[0].GetReview().GetWhat() != pb.ReviewUpdate_WHAT_FINISHED || ev.Events[0].GetReview().GetReviewId() != 1 ||
		ev.Events[0].Detail != "review 1 (Add A) is done: One dropped error." {
		t.Errorf("brave-otter's poll = %v, want the review done", ev.Events)
	}

	decided := &pb.DecideFindingsResponse{}
	c.ok(decided, "review", "accept", "1", "1", "-s", "brave-otter", "--reason", "will fix")
	if d := decided.Findings[0]; d.Decided.GetModel() != "gemini-4-neon" || d.Decided.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT {
		t.Errorf("accepted finding stamp = %v, want implementer model gemini-4-neon + AGENT", d.Decided)
	}
	c.ok(decided, "review", "dismiss", "1", "2", "-s", "brave-otter", "--reason", "not worth it")
	if d := decided.Findings[0]; d.Decision != pb.FindingDecision_FINDING_DECISION_DISMISSED || d.Decided.Reason != "not worth it" || d.Decided.Session != "brave-otter" {
		t.Errorf("dismissed = %v", d)
	}
	if _, e := c.fails("review", "dismiss", "1", "2", "-s", "brave-otter", "--reason", "again"); e.Code != api.CodeConflict {
		t.Errorf("dismiss twice = %v, want CONFLICT", e)
	}
	c.ok(decided, "review", "reopen", "1", "2", "-s", "brave-otter")
	if d := decided.Findings[0]; d.Decision != pb.FindingDecision_FINDING_DECISION_OPEN || d.Decided != nil {
		t.Errorf("reopened = %v", d)
	}

	// The link is the review's cockpit page: in the review's JSON, and all
	// the plain output says.
	link := struct {
		CockpitURL string `json:"cockpitUrl"`
	}{}
	c.ok(&link, "review", "link", "1")
	addr, _ := c.cli.controller()
	if link.CockpitURL != "http://"+addr+"/reviews/1" {
		t.Errorf("link = %q", link.CockpitURL)
	}
	if code, stdout, stderr := c.hotbed("review", "link", "1"); code != 0 || stdout != "http://"+addr+"/reviews/1\n" {
		t.Errorf("review link: exit %d, stdout %q (stderr %q); want the URL alone", code, stdout, stderr)
	}

	// The user responds in the cockpit; the requester reads it.
	if _, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, FindingId: 1, Quick: pb.QuickResponse_QUICK_RESPONSE_FIX_IF_VERIFIED, Text: "and add a test", ActorKind: pb.ActorKind_ACTOR_KIND_USER}); err != nil {
		t.Fatal(err)
	}
	if _, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, Text: "thanks", ActorKind: pb.ActorKind_ACTOR_KIND_USER}); err != nil {
		t.Fatal(err)
	}
	responses := &pb.ListResponsesResponse{}
	c.ok(responses, "review", "responses", "1")
	if len(responses.Responses) != 2 || responses.Responses[0].Quick != pb.QuickResponse_QUICK_RESPONSE_FIX_IF_VERIFIED ||
		responses.Responses[0].FindingId != 1 || responses.Responses[0].By.Session != "" ||
		responses.Responses[0].By.ActorKind != pb.ActorKind_ACTOR_KIND_USER || responses.Responses[1].Text != "thanks" {
		t.Fatalf("responses = %v", responses.Responses)
	}
	c.ok(responses, "review", "responses", "1")
	if len(responses.Responses) != 0 {
		t.Errorf("responses again = %v, want none new", responses.Responses)
	}
	c.ok(ev, "poll", "-s", "brave-otter", "--timeout", "5")
	if !slices.ContainsFunc(ev.Events, func(e *pb.SessionEvent) bool {
		return e.GetReview().GetWhat() == pb.ReviewUpdate_WHAT_RESPONDED && e.Detail == `the user on finding 1 (A ignores its error) of review 1: fix if verified; "and add a test"`
	}) {
		t.Errorf("brave-otter's events = %v, want the user's response", ev.Events)
	}

	// The requester replies; its own reply is no news to its poll.
	c.ok(nil, "review", "respond", "1", "--finding", "1", "--comment", "verified and fixed", "-s", "brave-otter")
	c.ok(ev, "poll", "-s", "brave-otter", "--timeout", "1")
	if len(ev.Events) != 0 {
		t.Errorf("poll after the session's own reply = %v, want nothing", ev.Events)
	}

	r = c.review(1)
	if got := r.Findings[0]; got.Quick != pb.QuickResponse_QUICK_RESPONSE_FIX_IF_VERIFIED ||
		got.QuickBy.GetActorKind() != pb.ActorKind_ACTOR_KIND_USER ||
		got.Responses != 2 || got.Decision != pb.FindingDecision_FINDING_DECISION_ACCEPTED {
		t.Errorf("finding 1 = %v", got)
	}
	want := []string{
		"requested by brave-otter", "started by calm-heron", "found 1 by calm-heron", "found 2 by calm-heron", "finished by calm-heron",
		"accepted 1 by brave-otter", "dismissed 2 by brave-otter", "reopened 2 by brave-otter",
		"responded 1 by user", "responded by user", "responded 1 by brave-otter",
	}
	if got := reviewWhats(r); !slices.Equal(got, want) {
		t.Errorf("events = %v\nwant %v", got, want)
	}
	ls := &pb.ListReviewsResponse{}
	c.ok(ls, "review", "ls")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Important != 1 || ls.Reviews[0].Nits != 1 || ls.Reviews[0].Open != 1 || ls.Reviews[0].Responses != 3 || ls.Reviews[0].Findings != nil {
		t.Errorf("review ls = %v", ls.Reviews)
	}
	projects := &pb.ListProjectsResponse{}
	c.ok(projects, "project", "ls")
	if p := projects.Projects[0]; p.Name != "test" || p.ActiveReviews != 0 || p.ReviewsToDecide != 1 {
		t.Errorf("project = %v, want one review to decide", p)
	}
}

// Uncommitted work is reviewed as a snapshot commit on HEAD, which git
// keeps.
func TestReviewSnapshotsUncommittedWork(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)
	write(t, filepath.Join(v.dir, "a.go"), "package a\n\nfunc A() { panic(1) }\n")
	write(t, filepath.Join(v.dir, "new.go"), "package a\n")
	r := &pb.Review{}
	c.ok(r, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	if r.SnapshotOf != v.head || r.Head == v.head || r.Base != v.main || r.Title != "work at "+r.Head[:8] {
		t.Fatalf("review of uncommitted work = %v", r)
	}
	if got := gitIn(t, v.dir, "show", r.Head+":a.go"); got != "package a\n\nfunc A() { panic(1) }" {
		t.Errorf("the snapshot's a.go = %q", got)
	}
	if got := gitIn(t, v.dir, "rev-parse", "refs/hotbed/reviews/"+r.Head); got != r.Head {
		t.Errorf("snapshot pinned at %q", got)
	}
	if status := gitIn(t, v.dir, "status", "--porcelain"); status != "M a.go\n?? new.go" && status != " M a.go\n?? new.go" {
		t.Errorf("the request changed the checkout: %q", status)
	}

	c.ok(r, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--whole", "--head", "HEAD")
	if r.Base != "" || r.Head != v.head || r.SnapshotOf != "" {
		t.Errorf("--whole --head HEAD = %v", r)
	}
}

// A review fails, or is cancelled, with why; its requester hears of a
// failure; ends are final.
func TestReviewEnds(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	if _, e := c.fails("review", "fail", "1", "-s", "calm-heron", "--reason", " "); e.Code != api.CodeInvalidArgs {
		t.Errorf("fail without a reason = %v, want INVALID_ARGS", e)
	}
	r := &pb.Review{}
	c.ok(r, "review", "fail", "1", "-s", "calm-heron", "--reason", "head does not build")
	if r.State != pb.ReviewState_REVIEW_STATE_FAILED || r.Summary != "head does not build" || r.Ended.Session != "calm-heron" {
		t.Errorf("failed review = %v", r)
	}
	ev := &pb.SessionEvents{}
	c.ok(ev, "poll", "-s", "brave-otter", "--timeout", "5")
	if !slices.ContainsFunc(ev.Events, func(e *pb.SessionEvent) bool {
		return e.GetReview().GetWhat() == pb.ReviewUpdate_WHAT_FAILED && e.GetReview().GetReviewId() == 1
	}) {
		t.Errorf("brave-otter's events = %v, want the failure", ev.Events)
	}
	if _, e := c.fails("review", "finish", "1", "-s", "calm-heron", "--summary", "after all"); e.Code != api.CodeConflict {
		t.Errorf("finish a failed review = %v, want CONFLICT", e)
	}

	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	if _, e := c.failsIn(twoFindings, "review", "findings", "2", "-s", "calm-heron"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "not started") {
		t.Errorf("findings before start = %v, want CONFLICT", e)
	}
	c.ok(r, "review", "cancel", "2", "-s", "brave-otter", "--reason", "merged already")
	if r.State != pb.ReviewState_REVIEW_STATE_CANCELLED || r.Summary != "merged already" {
		t.Errorf("cancelled review = %v", r)
	}
	if _, e := c.fails("review", "cancel", "2", "-s", "brave-otter"); e.Code != api.CodeConflict {
		t.Errorf("cancel twice = %v, want CONFLICT", e)
	}
	if _, e := c.fails("review", "start", "2", "-s", "calm-heron", "--model", "claude-opus-5-5"); e.Code != api.CodeConflict {
		t.Errorf("start a cancelled review = %v, want CONFLICT", e)
	}
	ls := &pb.ListReviewsResponse{}
	c.ok(ls, "review", "ls", "--state", "failed")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != 1 {
		t.Errorf("ls --state failed = %v", ls.Reviews)
	}
}

// Reviews stay in their project and require a real version to review.
func TestReviewRefusals(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")

	c.ok(nil, "project", "add", "other")
	c.ok(nil, "session", "start", "far-fox", "-p", "other")
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	if _, e := c.fails("review", "start", "2", "-s", "far-fox", "--model", "claude-opus-5-5"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "is project test's") {
		t.Errorf("start another project's review = %v, want CONFLICT", e)
	}
	if _, e := c.fails("review", "respond", "1", "--comment", "wrong project", "-s", "far-fox"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "is project test's") {
		t.Errorf("respond to another project's review = %v, want CONFLICT", e)
	}
	ls := &pb.ListReviewsResponse{}
	c.ok(ls, "review", "ls", "-p", "other")
	if len(ls.Reviews) != 0 {
		t.Errorf("other's reviews = %v", ls.Reviews)
	}
	c.ok(ls, "review", "ls", "--all-projects", "--limit", "1")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != 2 {
		t.Errorf("ls --all-projects --limit 1 = %v", ls.Reviews)
	}

	if _, e := c.fails("review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--whole", "--base", "HEAD"); e.Code != api.CodeInvalidArgs {
		t.Errorf("--whole --base = %v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--base", v.head, "--head", v.head); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "no changes") {
		t.Errorf("head at base = %v, want INVALID_ARGS", e)
	}
	gitIn(t, v.dir, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	if _, e := c.fails("review", "request", "-s", "brave-otter", "--model", "gemini-4-neon"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "no origin/HEAD") {
		t.Errorf("no origin/HEAD = %v, want INVALID_ARGS", e)
	}
	c.chdir(t.TempDir())
	if _, e := c.fails("review", "request", "-s", "brave-otter", "--model", "gemini-4-neon"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "not in one") {
		t.Errorf("request outside a checkout = %v, want INVALID_ARGS", e)
	}
}

// A reviewer that found nothing says so: no findings, and an event that
// says it reported none.
func TestReviewFindingsNoneFound(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	found := &pb.AddFindingsResponse{}
	c.okIn(`{"findings": []}`, found, "review", "findings", "1", "-s", "calm-heron")
	if len(found.Findings) != 0 {
		t.Errorf("findings of an empty report = %v, want none", found.Findings)
	}
	// No JSON at all is still no report.
	if _, e := c.failsIn(" \n", "review", "findings", "1", "-s", "calm-heron"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "no JSON") {
		t.Errorf("findings with no JSON = %v, want INVALID_ARGS", e)
	}
	c.ok(nil, "review", "finish", "1", "-s", "calm-heron", "--summary", "nothing survived")
	r := c.review(1)
	if len(r.Findings) != 0 || r.Report != "" {
		t.Errorf("review = %v, want no findings and no report", r)
	}
	// Done with nothing to resolve, it closed by itself as it finished.
	want := []string{"requested by brave-otter", "started by calm-heron", "found none by calm-heron", "finished by calm-heron", "closed by calm-heron"}
	if got := reviewWhats(r); !slices.Equal(got, want) {
		t.Errorf("events = %v\nwant %v", got, want)
	}
}

// reviewerReport is what a reviewer in a network-isolated sandbox writes:
// prose that quotes the convention, then its findings block, last.
const reviewerReport = "# Review of work\n\nA drops an error; the package lacks a doc comment.\n\n" +
	"The instructions' example, quoted:\n\n````markdown\n```json hotbed-findings\n{\"findings\": []}\n```\n````\n\n" +
	"```json hotbed-findings\n" + twoFindings + "\n```\n"

// A reviewer that cannot reach hotbed ends its report with its findings in
// a json hotbed-findings block; its caller records them, and the review
// keeps the whole report.
func TestReviewFindingsFromReport(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	file := func(name, text string) string {
		p := filepath.Join(t.TempDir(), name)
		write(t, p, text)
		return p
	}

	refusals := map[string]struct{ report, says string }{
		"no block":                 {"# Review\n\nno findings\n", "no ```json hotbed-findings block"},
		"unclosed block":           {"# Review\n\n```json hotbed-findings\n{\"findings\": []}\n", "never closed"},
		"not findings":             {"```json hotbed-findings\n[1, 2]\n```\n", `is not {"findings": [...]}`},
		"bad finding":              {"```json hotbed-findings\n{\"findings\": [{\"summary\": \"x\", \"severity\": \"huge\"}]}\n```\n", `severity "huge"`},
		"only a quoted block":      {"# Review\n\n````markdown\n```json hotbed-findings\n{\"findings\": []}\n```\n````\n", "no ```json hotbed-findings block"},
		"a quoted block in tildes": {"~~~\n```json hotbed-findings\n{\"findings\": []}\n```\n~~~\n", "no ```json hotbed-findings block"},
		"only blanks":              {" \n\n", "is empty"},
	}
	for name, tc := range refusals {
		if _, e := c.fails("review", "findings", "1", "-s", "calm-heron", "--from-report", file("report.md", tc.report)); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, tc.says) {
			t.Errorf("report with %s = %v, want INVALID_ARGS saying %q", name, e, tc.says)
		}
	}
	report := file("report.md", reviewerReport+"\n## Appendix: the convention\n\n````\n```json hotbed-findings\n{\"findings\": []}\n```\n````\n")
	if _, e := c.fails("review", "findings", "1", "-s", "calm-heron", "--from-report", report, "--file", file("f.json", twoFindings)); e.Code != api.CodeInvalidArgs {
		t.Errorf("--from-report with --file = %v, want INVALID_ARGS", e)
	}
	if r := c.review(1); len(r.Findings) != 0 || r.Report != "" {
		t.Fatalf("refused reports changed the review: %v", r)
	}

	found := &pb.AddFindingsResponse{}
	c.ok(found, "review", "findings", "1", "-s", "calm-heron", "--from-report", report)
	if len(found.Findings) != 2 || found.Findings[0].Title != "A ignores its error" || len(found.Findings[0].Locations) != 2 || found.Findings[1].Severity != pb.FindingSeverity_FINDING_SEVERITY_NIT {
		t.Fatalf("findings of the report = %v, want its last block's two", found.Findings)
	}
	r := c.review(1)
	if !strings.HasPrefix(r.Report, strings.TrimSpace(reviewerReport)) || !strings.HasSuffix(r.Report, "````") {
		t.Errorf("kept report = %q, want the whole report", r.Report)
	}
	want := []string{"requested by brave-otter", "started by calm-heron", "reported by calm-heron", "found 1 by calm-heron", "found 2 by calm-heron"}
	if got := reviewWhats(r); !slices.Equal(got, want) {
		t.Errorf("events = %v\nwant %v", got, want)
	}
	ls := &pb.ListReviewsResponse{}
	c.ok(ls, "review", "ls")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Report != "" || ls.Reviews[0].Important != 1 {
		t.Errorf("review ls = %v, want the review without its report", ls.Reviews)
	}

	// A report of nothing found: kept, and none found.
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--base", v.main)
	c.ok(nil, "review", "start", "2", "-s", "calm-heron", "--model", "claude-opus-5-5")
	none := "No findings survived.\n\n```json hotbed-findings\n{\"findings\": []}\n```\n"
	c.ok(found, "review", "findings", "2", "-s", "calm-heron", "--from-report", file("none.md", none))
	if r := c.review(2); len(r.Findings) != 0 || r.Report != strings.TrimSpace(none) ||
		!slices.Equal(reviewWhats(r), []string{"requested by brave-otter", "started by calm-heron", "reported by calm-heron", "found none by calm-heron"}) {
		t.Errorf("review of an empty report = %v (events %v)", r, reviewWhats(r))
	}
}

// A finding fixed names the commit that fixed it, in full, and is handled:
// it takes no more responses until it is reopened. One invalid carries its
// evidence, and may still be disputed.
func TestReviewFindingsFixedAndInvalid(t *testing.T) {
	t.Parallel()
	c, user, v := reviewCluster(t)
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	c.okIn(twoFindings, nil, "review", "findings", "1", "-s", "calm-heron")
	c.ok(nil, "review", "accept", "1", "1", "-s", "brave-otter", "--reason", "fixing")

	decided := &pb.DecideFindingsResponse{}
	c.ok(decided, "review", "fixed", "1", "1", "-s", "brave-otter", "--commit", "work",
		"--where", "a.go:3-5", "--where", "a_test.go", "--notes", "Returns B's error; `TestA` covers it.")
	f := decided.Findings[0]
	want := &pb.Fix{Commit: v.head, Notes: "Returns B's error; `TestA` covers it.", Locations: []*pb.Location{{Path: "a.go", StartLine: 3, EndLine: 5}, {Path: "a_test.go"}}}
	if f.Decision != pb.FindingDecision_FINDING_DECISION_FIXED || !proto.Equal(f.Fix, want) || f.Decided.Session != "brave-otter" {
		t.Fatalf("fixed finding = %v, want fixed in %s", f, v.head)
	}

	// Handled: no more responses to it, from the user or an agent, and no
	// other decision but reopening.
	_, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, FindingId: 1, Quick: pb.QuickResponse_QUICK_RESPONSE_VERIFY})
	if api.CodeOf(err) != api.CodeConflict || !strings.Contains(err.Error(), "takes no more responses") {
		t.Errorf("the user's response to a fixed finding = %v, want CONFLICT", err)
	}
	if _, e := c.fails("review", "respond", "1", "--finding", "1", "--comment", "hm", "-s", "brave-otter"); e.Code != api.CodeConflict {
		t.Errorf("an agent's response to a fixed finding = %v, want CONFLICT", e)
	}
	if _, e := c.fails("review", "dismiss", "1", "1", "-s", "brave-otter", "--reason", "x"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "is fixed") {
		t.Errorf("dismiss a fixed finding = %v, want CONFLICT", e)
	}
	c.ok(nil, "review", "respond", "1", "--comment", "the review as a whole still takes them", "-s", "brave-otter")

	// The commit in full; a location a real one.
	for name, args := range map[string][]string{
		"no such commit":   {"--commit", "nosuch"},
		"a line backwards": {"--where", "a.go:5-3"},
		"no path":          {"--where", ":3"},
	} {
		if _, e := c.fails(append([]string{"review", "fixed", "1", "2", "-s", "brave-otter"}, args...)...); e.Code != api.CodeInvalidArgs {
			t.Errorf("fixed with %s = %v, want INVALID_ARGS", name, e)
		}
	}
	if _, err := user.DecideFindings(t.Context(), &pb.DecideFindingsRequest{ReviewId: 1, FindingIds: []int32{2}, Decision: pb.FindingDecision_FINDING_DECISION_FIXED, Fix: &pb.Fix{Commit: v.head[:8]}, SessionId: "brave-otter"}); api.CodeOf(err) != api.CodeInvalidArgs {
		t.Errorf("fixed in an abbreviated commit = %v, want INVALID_ARGS", err)
	}

	// Invalid needs its evidence, and still takes a dispute.
	if _, e := c.fails("review", "invalid", "1", "2", "-s", "brave-otter"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "evidence") {
		t.Errorf("invalid without evidence = %v, want INVALID_ARGS", e)
	}
	evidence := "The package comment is in `doc.go` at " + v.head[:8] + "."
	c.ok(decided, "review", "invalid", "1", "2", "-s", "brave-otter", "--evidence", evidence)
	if g := decided.Findings[0]; g.Decision != pb.FindingDecision_FINDING_DECISION_INVALID || g.Evidence != evidence || g.Fix != nil {
		t.Errorf("invalid finding = %v", g)
	}
	if _, e := c.fails("review", "fixed", "1", "2", "-s", "brave-otter"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "reopen it") {
		t.Errorf("fixed after invalid = %v, want CONFLICT", e)
	}
	if _, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, FindingId: 2, Text: "doc.go is empty"}); err != nil {
		t.Errorf("dispute an invalid finding: %v", err)
	}

	// Reopened, a fixed finding takes responses again, its fix gone.
	c.ok(decided, "review", "reopen", "1", "1", "-s", "brave-otter")
	if g := decided.Findings[0]; g.Decision != pb.FindingDecision_FINDING_DECISION_OPEN || g.Fix != nil {
		t.Errorf("reopened finding = %v", g)
	}
	if _, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, FindingId: 1, Text: "still broken"}); err != nil {
		t.Errorf("respond to a reopened finding: %v", err)
	}
	r := c.review(1)
	wantEvents := []string{
		"requested by brave-otter", "started by calm-heron", "found 1 by calm-heron", "found 2 by calm-heron", "accepted 1 by brave-otter",
		"fixed 1 by brave-otter", "responded by brave-otter", "invalid 2 by brave-otter", "responded 2 by user", "reopened 1 by brave-otter", "responded 1 by user",
	}
	if got := reviewWhats(r); !slices.Equal(got, wantEvents) {
		t.Errorf("events = %v\nwant %v", got, wantEvents)
	}
}

// Multiple reviewers (including sub-agents sharing one parent session and
// inheriting the same T3CODE_THREAD_ID) can review the same review with
// distinct models; each finding keeps its reviewer's exact model, and
// implementer decisions (including won't fix, reject alias) and user vs agent
// quick responses are attributed unambiguously.
func TestReviewMultiReviewerSubagentsAndAttribution(t *testing.T) {
	t.Parallel()
	c, user, _ := reviewCluster(t)
	c.setenv("T3CODE_THREAD_ID", "thread-parent-123")

	// Start a session with a model and T3 thread ID; review request inherits its model.
	sess := &pb.Session{}
	c.ok(sess, "session", "start", "impl-owl", "-p", "test", "--model", "gemini-4-neon")
	if sess.Model != "gemini-4-neon" || sess.T3CodeThreadId != "thread-parent-123" {
		t.Fatalf("started session = %v", sess)
	}
	search := &pb.SearchSessionsResponse{}
	c.ok(search, "session", "search", "thread-parent-123")
	if len(search.Sessions) != 1 || search.Sessions[0].Model != "gemini-4-neon" {
		t.Fatalf("session search = %v", search.Sessions)
	}

	// Request inherits implementer model from the bound session (impl-owl).
	r := &pb.Review{}
	c.ok(r, "review", "request", "--title", "Multi-reviewer test")
	if r.ImplementerModel != "gemini-4-neon" || r.Implementer.GetSession() != "impl-owl" ||
		r.Implementer.GetT3CodeThreadId() != "thread-parent-123" {
		t.Fatalf("requested review = %v", r)
	}

	// Two sub-agents inside the SAME parent session (impl-owl) start reviewing with different models.
	c.ok(r, "review", "start", "1", "--model", "claude-opus-4-6", "--subagent", "claude-adv")
	c.ok(r, "review", "start", "1", "--model", "gpt-5.5-codex", "--subagent", "codex-adv")
	if len(r.Reviewers) != 2 || r.Model != "claude-opus-4-6, gpt-5.5-codex" {
		t.Fatalf("reviewers = %v, model=%q", r.Reviewers, r.Model)
	}

	// Ambiguous findings call in the shared session without --reviewer/--model/--subagent fails hard.
	if _, e := c.failsIn(`{"findings": [{"summary": "ambiguous", "severity": "nit"}]}`, "review", "findings", "1"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "2 active reviewers") {
		t.Errorf("ambiguous findings = %v, want CONFLICT naming 2 active reviewers", e)
	}

	// Each sub-agent submits findings attributed to its exact reviewer and model.
	f1 := &pb.AddFindingsResponse{}
	c.okIn(`{"findings": [{"summary": "Race on lock", "severity": "important", "verdict": "CONFIRMED", "file": "a.go", "line": 3}]}`, f1,
		"review", "findings", "1", "--reviewer", "1")
	if f1.Findings[0].ReviewerId != 1 || f1.Findings[0].Found.GetModel() != "claude-opus-4-6" || f1.Findings[0].Found.GetSubagent() != "claude-adv" {
		t.Fatalf("finding from reviewer 1 = %v", f1.Findings[0])
	}
	f2 := &pb.AddFindingsResponse{}
	c.okIn(`{"findings": [{"summary": "Unbounded buffer", "severity": "pre_existing", "file": "a.go", "line": 4}]}`, f2,
		"review", "findings", "1", "--model", "gpt-5.5-codex")
	if f2.Findings[0].ReviewerId != 2 || f2.Findings[0].Found.GetModel() != "gpt-5.5-codex" || f2.Findings[0].Found.GetSubagent() != "codex-adv" {
		t.Fatalf("finding from reviewer 2 = %v", f2.Findings[0])
	}

	// Reviewer 1 finishes while reviewer 2 is still running: overall review stays IN_PROGRESS.
	c.ok(r, "review", "finish", "1", "--reviewer", "1", "--summary", "Found one race")
	if r.State != pb.ReviewState_REVIEW_STATE_IN_PROGRESS || r.Reviewers[0].State != pb.ReviewerState_REVIEWER_STATE_DONE || r.Reviewers[1].State != pb.ReviewerState_REVIEWER_STATE_IN_PROGRESS {
		t.Fatalf("after reviewer 1 finish = %v", r)
	}

	// Reviewer 2 finishes (only remaining active reviewer in this session, so no selector needed): review becomes DONE.
	c.ok(r, "review", "finish", "1", "--summary", "Found one pre-existing issue")
	if r.State != pb.ReviewState_REVIEW_STATE_DONE || r.Reviewers[1].State != pb.ReviewerState_REVIEWER_STATE_DONE ||
		r.Reviewers[0].FindingsCount != 1 || r.Reviewers[1].FindingsCount != 1 {
		t.Fatalf("after reviewer 2 finish = %v", r)
	}

	// A third reviewer in a separate session can still join a DONE review and finish.
	c.ok(r, "review", "start", "1", "-s", "calm-heron", "--model", "o4-mini")
	if r.State != pb.ReviewState_REVIEW_STATE_IN_PROGRESS || len(r.Reviewers) != 3 {
		t.Fatalf("after 3rd reviewer start = %v", r)
	}
	c.ok(r, "review", "finish", "1", "-s", "calm-heron", "--summary", "Looks clean")
	if r.State != pb.ReviewState_REVIEW_STATE_DONE || r.Model != "claude-opus-4-6, gpt-5.5-codex, o4-mini" {
		t.Fatalf("after 3rd reviewer finish = %v", r)
	}

	// Implementer marks finding 1 won't fix and finding 2 rejected (alias for dismiss).
	dec := &pb.DecideFindingsResponse{}
	c.ok(dec, "review", "wont-fix", "1", "1", "--reason", "accepted tradeoff")
	if d := dec.Findings[0]; d.Decision != pb.FindingDecision_FINDING_DECISION_WONT_FIX ||
		d.Decided.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT ||
		d.Decided.GetModel() != "gemini-4-neon" || d.Decided.GetReason() != "accepted tradeoff" {
		t.Fatalf("wont-fix finding = %v", d)
	}
	c.ok(dec, "review", "reject", "1", "2", "--reason", "out of scope")
	if d := dec.Findings[0]; d.Decision != pb.FindingDecision_FINDING_DECISION_DISMISSED ||
		d.Decided.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT || d.Decided.GetModel() != "gemini-4-neon" {
		t.Fatalf("rejected finding = %v", d)
	}

	// Agent calling `review respond` WITHOUT -s uses its bound session (ACTOR_KIND_AGENT), NEVER user!
	c.ok(nil, "review", "respond", "1", "--finding", "1", "--quick", "wont-fix", "--comment", "agent proposing wont-fix")
	r = c.review(1)
	if r.Findings[0].Quick != pb.QuickResponse_QUICK_RESPONSE_WONT_FIX ||
		r.Findings[0].QuickBy.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT ||
		r.Findings[0].QuickBy.GetSession() != "impl-owl" ||
		r.Findings[0].QuickBy.GetModel() != "gemini-4-neon" {
		t.Fatalf("agent quick response attribution = %v", r.Findings[0].QuickBy)
	}

	// User clicking "Verify" in the cockpit (or CLI --as-user) clearly overrides quick_by with ACTOR_KIND_USER.
	if _, err := user.Respond(t.Context(), &pb.RespondRequest{ReviewId: 1, FindingId: 1, Quick: pb.QuickResponse_QUICK_RESPONSE_VERIFY, Text: "please double check", ActorKind: pb.ActorKind_ACTOR_KIND_USER}); err != nil {
		t.Fatal(err)
	}
	r = c.review(1)
	if r.Findings[0].Quick != pb.QuickResponse_QUICK_RESPONSE_VERIFY ||
		r.Findings[0].QuickBy.GetActorKind() != pb.ActorKind_ACTOR_KIND_USER ||
		r.Findings[0].QuickBy.GetSession() != "" {
		t.Fatalf("user quick response attribution = %v", r.Findings[0].QuickBy)
	}

	// CLI --as-user also stamps ACTOR_KIND_USER even when a session is bound.
	c.ok(nil, "review", "respond", "1", "--finding", "2", "--quick", "wont-fix", "--as-user")
	r = c.review(1)
	if r.Findings[1].Quick != pb.QuickResponse_QUICK_RESPONSE_WONT_FIX ||
		r.Findings[1].QuickBy.GetActorKind() != pb.ActorKind_ACTOR_KIND_USER ||
		r.Findings[1].QuickBy.GetSession() != "" {
		t.Fatalf("--as-user quick response attribution = %v", r.Findings[1].QuickBy)
	}
}

// A response made with no session, named or bound, is the user's: the
// user responds from a shell as from the cockpit. One that names a session
// is that agent's, unless --as-user says it is the user's.
func TestReviewRespondsAsTheUserWithoutASession(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)
	c.setenv("HOTBED_SESSION", "")
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon")
	ev := &pb.ReviewEvent{}
	c.ok(ev, "review", "respond", "1", "--comment", "from a shell")
	if ev.By.GetActorKind() != pb.ActorKind_ACTOR_KIND_USER || ev.By.GetSession() != "" || ev.Text != "from a shell" {
		t.Errorf("response with no session = %v, want the user's", ev)
	}
	c.ok(ev, "review", "respond", "1", "--comment", "from an agent", "-s", "calm-heron")
	if ev.By.GetActorKind() != pb.ActorKind_ACTOR_KIND_AGENT || ev.By.GetSession() != "calm-heron" {
		t.Errorf("response naming calm-heron = %v, want the agent's", ev)
	}
	// --as-user outweighs a session named: the response is the user's.
	c.ok(ev, "review", "respond", "1", "--comment", "as the user", "-s", "calm-heron", "--as-user")
	if ev.By.GetActorKind() != pb.ActorKind_ACTOR_KIND_USER || ev.By.GetSession() != "" {
		t.Errorf("--as-user naming calm-heron = %v, want the user's", ev)
	}
}

// Pre-existing / out-of-diff findings flagged by a reviewer stay on the review
// until the implementer triages every finding (deferring real out-of-scope ones)
// and closes the review, at which point deferred findings become normal board
// issues linked back to the finding.
func TestReviewPreExistingDeferredToBoardOnClose(t *testing.T) {
	t.Parallel()
	c, _, repo := reviewCluster(t)

	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Tighten lease renewal")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")

	findingsJSON := `{
		"findings": [
			{
				"short_summary": "Renewal ignores context cancel",
				"summary": "The new loop does not check ctx.Done().",
				"severity": "important",
				"category": "correctness",
				"verdict": "CONFIRMED",
				"file": "a.go",
				"line": 3
			},
			{
				"short_summary": "Unrelated cache never evicts",
				"summary": "cache.go holds every entry forever (pre-existing outside this diff).",
				"failure_scenario": "Memory grows linearly with unique keys.",
				"severity": "pre_existing",
				"category": "efficiency",
				"verdict": "CONFIRMED",
				"locations": [{"path": "cache.go", "start_line": 14, "end_line": 18, "excerpt": "c.m[k] = v\n"}]
			},
			{
				"short_summary": "Old helper may nil-deref",
				"summary": "Possible nil in old.go.",
				"severity": "pre_existing",
				"file": "old.go",
				"line": 7
			}
		]
	}`
	c.okIn(findingsJSON, nil, "review", "findings", "1", "-s", "calm-heron")
	c.ok(nil, "review", "finish", "1", "-s", "calm-heron", "--summary", "1 in-diff, 2 pre-existing")

	// Closing before the implementer has triaged findings is refused.
	if _, e := c.fails("review", "close", "1", "-s", "brave-otter"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "undecided") {
		t.Fatalf("close with open findings = %v, want CONFLICT mentioning undecided", e)
	}

	// Fix the in-diff finding, defer the real pre-existing finding, mark the other invalid.
	c.ok(nil, "review", "fixed", "1", "1", "-s", "brave-otter", "--commit", repo.head, "--notes", "check ctx.Done")
	dec := &pb.DecideFindingsResponse{}
	c.ok(dec, "review", "defer", "1", "2", "-s", "brave-otter", "--reason", "real pre-existing issue; track separately")
	if dec.Findings[0].Decision != pb.FindingDecision_FINDING_DECISION_DEFERRED || dec.Findings[0].BoardTaskId != 0 {
		t.Fatalf("deferred finding before close = %v", dec.Findings[0])
	}
	// Before the last finding is decided, no board task exists yet.
	tasksBefore := &pb.ListBoardTasksResponse{}
	c.ok(tasksBefore, "board", "task", "ls", "-s", "brave-otter")
	if len(tasksBefore.Tasks) != 0 {
		t.Fatalf("board tasks before close = %d, want 0", len(tasksBefore.Tasks))
	}

	// Deciding the last finding resolves every one: the review closes by
	// itself, submitting the deferred finding as a normal board issue.
	last := &pb.DecideFindingsResponse{}
	c.ok(last, "review", "invalid", "1", "3", "-s", "brave-otter", "--evidence", "old.go:2 guards nil")
	if !last.ReviewClosed {
		t.Fatalf("deciding the last finding = %v, want the review closed", last)
	}

	// Closing by hand, as agents used to have to, returns it closed as it is.
	closed := &pb.Review{}
	c.ok(closed, "review", "close", "1", "-s", "brave-otter", "--reason", "triaged all findings")
	if closed.State != pb.ReviewState_REVIEW_STATE_CLOSED || closed.Closed.GetSession() != "brave-otter" ||
		closed.Closed.GetReason() != "closed by itself: every finding resolved" {
		t.Fatalf("closed review = %v", closed)
	}
	if closed.Findings[0].BoardTaskId != 0 || closed.Findings[2].BoardTaskId != 0 {
		t.Fatalf("non-deferred findings should not have board_task_id: f1=%d f3=%d", closed.Findings[0].BoardTaskId, closed.Findings[2].BoardTaskId)
	}
	taskID := closed.Findings[1].BoardTaskId
	if taskID <= 0 {
		t.Fatalf("deferred finding should have board_task_id > 0, got %d", taskID)
	}

	// The created issue is a normal ready board task readable via `hotbed board read`.
	tasksAfter := &pb.ListBoardTasksResponse{}
	c.ok(tasksAfter, "board", "task", "ls", "-s", "brave-otter")
	if len(tasksAfter.Tasks) != 1 || tasksAfter.Tasks[0].Message.Id != taskID ||
		tasksAfter.Tasks[0].Message.Task.State != pb.BoardTaskState_BOARD_TASK_STATE_READY {
		t.Fatalf("board tasks after close = %v", tasksAfter.Tasks)
	}
	thread := &pb.GetBoardThreadResponse{}
	c.ok(thread, "board", "read", fmt.Sprint(taskID))
	if !strings.Contains(thread.Message.Text, "# Unrelated cache never evicts") ||
		!strings.Contains(thread.Message.Text, "cache.go:14-18") ||
		!strings.Contains(thread.Message.Text, "real pre-existing issue; track separately") ||
		thread.Message.Labels["review"] != "1" || thread.Message.Labels["pre-existing"] != "yes" {
		t.Fatalf("filed board thread = %+v", thread.Message)
	}

	// Post-close: cannot defer/reopen; closing again changes nothing.
	if _, e := c.fails("review", "reopen", "1", "2", "-s", "brave-otter"); e.Code != api.CodeConflict {
		t.Errorf("reopen after close = %v, want CONFLICT", e)
	}
	again := &pb.Review{}
	c.ok(again, "review", "close", "1", "-s", "brave-otter")
	if again.Closed.GetAt() != closed.Closed.GetAt() {
		t.Errorf("close twice = %v, want the close as it was", again.Closed)
	}
}

// Both `review request` and `review start` return plain-text and JSON
// instructions to conduct the review via T3 Code's orchestrator sub-agent
// facility (defaulting to Claude claude-opus-5-5, capped at 4 rounds with
// late-round convergence guidance), while `review show` does not persist it.
func TestReviewRequestAndStartReturnOrchestratorInstructions(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)

	code, stdout, stderr := c.hotbed("review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Add A")
	if code != 0 {
		t.Fatalf("review request plain: exit %d, stderr=%q", code, stderr)
	}
	for _, want := range []string{
		"#1",
		v.main + ".." + v.head,
		"orchestrator_capabilities",
		"delegate_task",
		"claude-opus-5-5",
		"Review round 1 of 4",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("review request plain output missing %q:\n%s", want, stdout)
		}
	}

	code, stdout, stderr = c.hotbed("review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")
	if code != 0 {
		t.Fatalf("review start plain: exit %d, stderr=%q", code, stderr)
	}
	for _, want := range []string{
		"#1",
		"in-progress",
		"orchestrator_capabilities",
		"delegate_task",
		"claude-opus-5-5",
		"--reviewer 1",
		"do not spawn nested sub-agents",
		"Review round 1 of 4",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("review start plain output missing %q:\n%s", want, stdout)
		}
	}

	// JSON output carries reminder on request/start, while `review show` does not persist it.
	if shown := c.review(1); shown.GetReminder() != "" {
		t.Errorf("review show persisted reminder = %q, want empty", shown.GetReminder())
	}

	// Rounds 2, 3 (late round), and 4 (final round) tighten the instructions.
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Round 2")
	r3 := &pb.Review{}
	c.ok(r3, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Round 3")
	if !strings.Contains(r3.GetReminder(), "Review round 3 of 4 (late round") || !strings.Contains(r3.GetReminder(), "extremely important") {
		t.Errorf("round 3 request reminder = %q, want late-round convergence guidance", r3.GetReminder())
	}
	s3 := &pb.Review{}
	c.ok(s3, "review", "start", "3", "-s", "calm-heron", "--model", "claude-opus-5-5")
	if !strings.Contains(s3.GetReminder(), "Review round 3 of 4 (late round") || !strings.Contains(s3.GetReminder(), "cannot be deferred") {
		t.Errorf("round 3 start reminder = %q, want late-round convergence guidance", s3.GetReminder())
	}
	r4 := &pb.Review{}
	c.ok(r4, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Round 4")
	if !strings.Contains(r4.GetReminder(), "Review round 4 of 4 (final round") || !strings.Contains(r4.GetReminder(), "do not start further review rounds") {
		t.Errorf("round 4 request reminder = %q, want final-round guidance", r4.GetReminder())
	}
}

// Walkthroughs attach hunk-level narratives (from commits, auto-filtered diff,
// or an explicit JSON plan with hunk splits, folds, and noise filtering
// into the final Other changes step), round-trip via walkthrough-show, and
// support step/hunk-anchored comments via review respond.
func TestReviewWalkthroughRoundTrip(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)

	// Add an import-only change, a substantive function, and a generated file
	// across two commits so both --from-commits and --plan-file exercise
	// noise filtering and multi-step hunk composition.
	write(t, filepath.Join(v.dir, "a.go"), "package a\n\nimport (\n\t\"fmt\"\n)\n\nfunc A() {\n\tfmt.Println(\"hello\")\n}\n\nfunc B() int {\n\treturn 42\n}\n")
	write(t, filepath.Join(v.dir, "gen.pb.go"), "// Code generated by protoc-gen-go. DO NOT EDIT.\npackage a\n\nconst GenVersion = 1\n")
	gitIn(t, v.dir, "add", ".")
	gitIn(t, v.dir, "commit", "-qm", "Add B and generated protobuf")

	r := &pb.Review{}
	c.ok(r, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Walkthrough test")

	// 1. --from-diff extracts the immutable diff and separates generated files into Other changes.
	wtDiff := &pb.ReviewWalkthrough{}
	c.ok(wtDiff, "review", "walkthrough", "1", "-s", "brave-otter", "--from-diff")
	if wtDiff.ReviewId != 1 || len(wtDiff.Files) != 2 || len(wtDiff.Hunks) < 2 {
		t.Fatalf("from-diff walkthrough = %+v", wtDiff)
	}
	if wtDiff.Stats.GetGeneratedLines() == 0 {
		t.Errorf("expected generated lines counted in stats, got %+v", wtDiff.Stats)
	}
	if wtDiff.CockpitUrl == "" || !strings.HasSuffix(wtDiff.CockpitUrl, "/reviews/1") {
		t.Errorf("walkthrough cockpit_url = %q, want .../reviews/1", wtDiff.CockpitUrl)
	}

	// 2. --from-commits turns each commit into a step and moves generated noise to the final Other step.
	wtCommits := &pb.ReviewWalkthrough{}
	c.ok(wtCommits, "review", "walkthrough", "1", "-s", "brave-otter", "--from-commits")
	if len(wtCommits.Steps) < 2 {
		t.Fatalf("from-commits steps = %d, want >= 2", len(wtCommits.Steps))
	}
	lastStep := wtCommits.Steps[len(wtCommits.Steps)-1]
	if lastStep.Kind != pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER {
		t.Errorf("last step kind = %v, want OTHER", lastStep.Kind)
	}

	// 3. --plan-file compiles a hunk-level plan splitting a single hunk across steps with a fold.
	var aHunkID string
	for _, h := range wtDiff.Hunks {
		if h.Path == "a.go" {
			aHunkID = h.Id
			break
		}
	}
	if aHunkID == "" {
		t.Fatalf("missing hunk for a.go in %+v", wtDiff.Hunks)
	}
	planPath := filepath.Join(v.dir, "plan.json")
	write(t, planPath, fmt.Sprintf(`{
		"overview": "Adds A and B.",
		"other_summary": "Generated protobuf output.",
		"steps": [
			{"title": "Implement A", "kind": "core", "narrative": "Adds greeting.", "hunks": [{"hunk_id": %q, "line_start": 1, "line_end": 8, "note": "Prints hello", "folds": [{"start_line": 2, "end_line": 4, "reason": "import block"}]}]},
			{"title": "Implement B", "kind": "supporting", "narrative": "Returns 42.", "hunks": [{"hunk_id": %q, "line_start": 9, "line_end": 12}]}
		]
	}`, aHunkID, aHunkID))

	wtPlan := &pb.ReviewWalkthrough{}
	c.ok(wtPlan, "review", "walkthrough", "1", "-s", "brave-otter", "--plan-file", planPath)
	if len(wtPlan.Steps) != 3 {
		t.Fatalf("plan steps = %d, want 3 (2 narrative + 1 Other)", len(wtPlan.Steps))
	}
	if wtPlan.Steps[0].Title != "Implement A" || len(wtPlan.Steps[0].Hunks[0].Folds) != 1 {
		t.Errorf("step 1 = %+v", wtPlan.Steps[0])
	}
	if wtPlan.Steps[2].Kind != pb.WalkthroughStepKind_WALKTHROUGH_STEP_KIND_OTHER {
		t.Errorf("step 3 kind = %v, want OTHER", wtPlan.Steps[2].Kind)
	}

	// 4. walkthrough-show retrieves the saved walkthrough and review show records metadata.
	fetched := &pb.ReviewWalkthrough{}
	c.ok(fetched, "review", "walkthrough-show", "1")
	if fetched.Overview != "Adds A and B." || len(fetched.Steps) != 3 {
		t.Errorf("walkthrough-show = %+v", fetched)
	}
	rev := c.review(1)
	if rev.WalkthroughUpdatedAt == 0 || rev.WalkthroughSteps != 3 {
		t.Errorf("review walkthrough metadata = (%d, %d), want non-zero updated_at and 3 steps", rev.WalkthroughUpdatedAt, rev.WalkthroughSteps)
	}

	// 5. Line/step/hunk-anchored user comment round-trips through review respond,
	// review responses, AND hotbed poll (returning full ReviewUpdate.response).
	ev := &pb.ReviewEvent{}
	c.ok(ev, "review", "respond", "1", "--as-user", "--step", "1", "--hunk", aHunkID, "--path", "a.go", "--side", "additions", "--line", "7", "--end-line", "9", "--comment", "Why fmt.Println instead of slog?")
	if ev.WalkthroughStep != 1 || ev.HunkId != aHunkID || ev.Path != "a.go" || ev.LineSide != "additions" || ev.StartLine != 7 || ev.EndLine != 9 {
		t.Errorf("respond event = %+v, want step=1 hunk=%s path=a.go side=additions 7..9", ev, aHunkID)
	}
	resps := &pb.ListResponsesResponse{}
	c.ok(resps, "review", "responses", "1", "--all")
	if len(resps.Responses) != 1 || resps.Responses[0].WalkthroughStep != 1 || resps.Responses[0].HunkId != aHunkID || resps.Responses[0].Path != "a.go" || resps.Responses[0].StartLine != 7 || resps.Responses[0].EndLine != 9 {
		t.Errorf("list responses = %+v", resps.Responses)
	}
	polled := &pb.SessionEvents{}
	c.ok(polled, "poll", "-s", "brave-otter", "--timeout", "1")
	foundComment := false
	for _, pe := range polled.Events {
		ru := pe.GetReview()
		if ru != nil && ru.GetWhat() == pb.ReviewUpdate_WHAT_RESPONDED && ru.GetReviewId() == 1 && ru.GetResponse() != nil {
			resp := ru.GetResponse()
			if resp.Text == "Why fmt.Println instead of slog?" && resp.Path == "a.go" && resp.StartLine == 7 && resp.EndLine == 9 && resp.HunkId == aHunkID {
				foundComment = true
			}
		}
	}
	if !foundComment {
		t.Errorf("poll did not return line-anchored user comment in ReviewUpdate.response: %+v", polled.Events)
	}

	// 6. Batched PR review submission (`hotbed review submit`) persists multiple
	// inline comments + overall comment + verdict and delivers a unified
	// ReviewUpdate.batch to `hotbed poll`.
	batch := &pb.ReviewBatch{}
	commentsJSON := fmt.Sprintf(`[
		{"path":"a.go","line_side":"additions","start_line":3,"end_line":5,"walkthrough_step":1,"hunk_id":%q,"text":"Extract helper here."},
		{"walkthrough_step":2,"text":"Add a regression test for empty input."}
	]`, aHunkID)
	c.ok(batch, "review", "submit", "1", "--as-user", "--verdict", "request_changes", "--comment", "Two small fixes before merge.", "--comments-json", commentsJSON)
	if batch.Id <= 0 || batch.ReviewId != 1 || batch.Verdict != pb.ReviewVerdict_REVIEW_VERDICT_REQUEST_CHANGES || len(batch.Comments) != 2 || !strings.Contains(batch.CockpitUrl, "/reviews/1") {
		t.Fatalf("review submit batch = %+v", batch)
	}
	polled2 := &pb.SessionEvents{}
	c.ok(polled2, "poll", "-s", "brave-otter", "--timeout", "1")
	foundBatch := false
	for _, pe := range polled2.Events {
		ru := pe.GetReview()
		if ru != nil && ru.GetWhat() == pb.ReviewUpdate_WHAT_RESPONDED && ru.GetReviewId() == 1 && ru.GetBatch() != nil {
			b := ru.GetBatch()
			if b.Id == batch.Id && b.Verdict == pb.ReviewVerdict_REVIEW_VERDICT_REQUEST_CHANGES && len(b.Comments) == 2 && b.Body == "Two small fixes before merge." {
				foundBatch = true
			}
		}
	}
	if !foundBatch {
		t.Errorf("poll did not return batched review in ReviewUpdate.batch: %+v", polled2.Events)
	}
}

// Regression test for board #17604:
// 1. If a reviewer's findings call is rejected (e.g. short_summary > 60 chars),
//    a subsequent `review finish` is refused instead of auto-closing clean.
// 2. Resubmitting valid findings clears the block and allows `finish`; `fail`
//    is still allowed even after a rejected findings submission.
// 3. `hotbed review reopen ID` (with no finding IDs) reopens a CLOSED review
//    back to DONE so the implementer can attach another reviewer pass/report
//    or reopen findings.
func TestReviewFinishRefusedAfterRejectedFindingsAndReopenClosedReview(t *testing.T) {
	t.Parallel()
	c, _, _ := reviewCluster(t)

	// Review #1: rejected findings blocks finish until fixed findings are submitted.
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Guard finish after bad findings")
	c.ok(nil, "review", "start", "1", "-s", "calm-heron", "--model", "claude-opus-5-5")

	badReport := filepath.Join(t.TempDir(), "bad.md")
	tooLong := strings.Repeat("x", 65)
	if err := os.WriteFile(badReport, []byte(fmt.Sprintf("Review report.\n\n```json hotbed-findings\n{\"findings\":[{\"short_summary\":%q,\"summary\":\"A real defect.\",\"severity\":\"important\",\"file\":\"a.go\",\"line\":3}]}\n```\n", tooLong)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, e := c.fails("review", "findings", "1", "-s", "calm-heron", "--from-report", badReport); e.Code != api.CodeInvalidArgs {
		t.Fatalf("bad findings = %+v, want INVALID_ARGS", e)
	}

	// Chained `review finish` must be refused and leave the review IN_PROGRESS (not CLOSED).
	if _, e := c.fails("review", "finish", "1", "-s", "calm-heron", "--summary", "looks clean"); e.Code != api.CodeConflict || !strings.Contains(e.Message, "last findings submission was rejected") {
		t.Fatalf("finish after rejected findings = %+v, want CONFLICT naming rejected findings", e)
	}
	rev1 := &pb.Review{}
	c.ok(rev1, "review", "show", "1")
	if rev1.State != pb.ReviewState_REVIEW_STATE_IN_PROGRESS {
		t.Fatalf("review 1 state after blocked finish = %v, want IN_PROGRESS", rev1.State)
	}
	if len(rev1.Reviewers) != 1 || !strings.Contains(rev1.Reviewers[0].LastFindingsError, "longer than 60 characters") {
		t.Fatalf("reviewer last_findings_error = %+v, want length error recorded", rev1.Reviewers)
	}

	// Resubmitting valid findings clears last_findings_error and allows finish.
	goodReport := filepath.Join(t.TempDir(), "good.md")
	if err := os.WriteFile(goodReport, []byte("Review report.\n\n```json hotbed-findings\n{\"findings\":[{\"short_summary\":\"A real defect\",\"summary\":\"A real defect.\",\"severity\":\"important\",\"file\":\"a.go\",\"line\":3}]}\n```\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.ok(nil, "review", "findings", "1", "-s", "calm-heron", "--from-report", goodReport)
	finished := &pb.Review{}
	c.ok(finished, "review", "finish", "1", "-s", "calm-heron", "--summary", "1 important finding")
	if finished.State != pb.ReviewState_REVIEW_STATE_DONE || len(finished.Findings) != 1 || finished.Reviewers[0].LastFindingsError != "" {
		t.Fatalf("finished review 1 = state=%v findings=%d err=%q", finished.State, len(finished.Findings), finished.Reviewers[0].LastFindingsError)
	}

	// Review #2: `review fail` is still allowed after a rejected findings call.
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Fail still works")
	c.ok(nil, "review", "start", "2", "-s", "calm-heron", "--model", "claude-opus-5-5")
	if _, e := c.fails("review", "findings", "2", "-s", "calm-heron", "--from-report", badReport); e.Code != api.CodeInvalidArgs {
		t.Fatalf("review 2 bad findings = %+v, want INVALID_ARGS", e)
	}
	failed := &pb.Review{}
	c.ok(failed, "review", "fail", "2", "-s", "calm-heron", "--reason", "aborted after malformed report")
	if failed.State != pb.ReviewState_REVIEW_STATE_FAILED {
		t.Fatalf("review 2 state after fail = %v, want FAILED", failed.State)
	}

	// Review #3: closed clean review can be reopened via `hotbed review reopen ID` (no finding IDs)
	// and have a reviewer pass + report attached afterward.
	c.ok(nil, "review", "request", "-s", "brave-otter", "--model", "gemini-4-neon", "--title", "Reopen closed review")
	c.ok(nil, "review", "start", "3", "-s", "calm-heron", "--model", "claude-opus-5-5")
	c.okIn(`{"findings":[]}`, nil, "review", "findings", "3", "-s", "calm-heron")
	closedClean := &pb.Review{}
	c.ok(closedClean, "review", "finish", "3", "-s", "calm-heron", "--summary", "no findings")
	if closedClean.State != pb.ReviewState_REVIEW_STATE_CLOSED {
		t.Fatalf("review 3 state = %v, want CLOSED", closedClean.State)
	}
	if _, e := c.fails("review", "start", "3", "-s", "calm-heron", "--model", "claude-opus-5-5"); e.Code != api.CodeConflict {
		t.Fatalf("start on closed review 3 = %+v, want CONFLICT", e)
	}

	reopened := &pb.DecideFindingsResponse{}
	c.ok(reopened, "review", "reopen", "3", "-s", "brave-otter")
	if reopened.ReviewClosed {
		t.Fatalf("reopened.ReviewClosed = true, want false")
	}
	rev3 := &pb.Review{}
	c.ok(rev3, "review", "show", "3")
	if rev3.State != pb.ReviewState_REVIEW_STATE_DONE || rev3.Closed != nil {
		t.Fatalf("review 3 after reopen = state=%v closed=%v, want DONE and nil closed", rev3.State, rev3.Closed)
	}

	// Now attach the missed reviewer report cleanly.
	c.ok(nil, "review", "start", "3", "-s", "calm-heron", "--model", "claude-opus-5-5")
	c.ok(nil, "review", "findings", "3", "-s", "calm-heron", "--from-report", goodReport)
	c.ok(rev3, "review", "finish", "3", "-s", "calm-heron", "--summary", "attached missed finding")
	if rev3.State != pb.ReviewState_REVIEW_STATE_DONE || len(rev3.Findings) != 1 {
		t.Fatalf("review 3 after attaching report = state=%v findings=%d", rev3.State, len(rev3.Findings))
	}
}

func TestReviewListFiltersAndIncludeFindings(t *testing.T) {
	t.Parallel()
	c, _, v := reviewCluster(t)
	c.chdir(t.TempDir())
	c.ok(nil, "session", "start", "thread-a", "-p", "test", "--t3code-thread-id", "t3-thread-a")
	c.ok(nil, "session", "start", "thread-b", "-p", "test", "--t3code-thread-id", "t3-thread-b")
	c.ok(nil, "session", "start", "rev-sub", "-p", "test", "--t3code-thread-id", "t3-subagent-1")
	c.chdir(v.dir)

	// Review #1 on branch "work" requested by thread-a, reviewed by rev-sub.
	r1 := &pb.Review{}
	c.ok(r1, "review", "request", "-s", "thread-a", "--model", "gemini-4-neon", "--title", "Thread A review")
	c.ok(nil, "review", "start", fmt.Sprint(r1.Id), "-s", "rev-sub", "--model", "claude-opus-5-5")
	c.okIn(twoFindings, nil, "review", "findings", fmt.Sprint(r1.Id), "-s", "rev-sub")
	c.ok(nil, "review", "finish", fmt.Sprint(r1.Id), "-s", "rev-sub", "--summary", "Found two things.")

	// Review #2 on another branch requested by thread-b.
	gitIn(t, v.dir, "checkout", "-b", "other-branch")
	write(t, filepath.Join(v.dir, "b.go"), "package a\n\nfunc B() {}\n")
	gitIn(t, v.dir, "add", "b.go")
	gitIn(t, v.dir, "commit", "-m", "add b")
	r2 := &pb.Review{}
	c.ok(r2, "review", "request", "-s", "thread-b", "--model", "gemini-4-neon", "--title", "Thread B review")

	// Filter by requester thread ID with --include-findings.
	ls := &pb.ListReviewsResponse{}
	c.ok(ls, "review", "ls", "--all-projects", "--t3code-thread-id", "t3-thread-a", "--include-findings")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != r1.Id {
		t.Fatalf("ls --t3code-thread-id t3-thread-a = %v, want only #%d", ls.Reviews, r1.Id)
	}
	if len(ls.Reviews[0].Findings) != 2 {
		t.Fatalf("findings count = %d, want 2", len(ls.Reviews[0].Findings))
	}
	if ls.Reviews[0].Findings[0].Locations[0].Excerpt != "" {
		t.Errorf("compact finding kept excerpt = %q, want stripped", ls.Reviews[0].Findings[0].Locations[0].Excerpt)
	}
	if ls.Reviews[0].Findings[0].Locations[0].Path == "" {
		t.Errorf("compact finding dropped location path")
	}

	// Filter by reviewer subagent thread ID also finds review #1.
	c.ok(ls, "review", "ls", "--all-projects", "--t3code-thread-id", "t3-subagent-1")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != r1.Id || len(ls.Reviews[0].Findings) != 0 {
		t.Fatalf("ls --t3code-thread-id t3-subagent-1 = %v, want #%d without findings", ls.Reviews, r1.Id)
	}

	// Filter by repo + branch finds only the review on that branch.
	c.ok(ls, "review", "ls", "--repo", r1.Repo, "--branch", "work", "--include-findings")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != r1.Id || len(ls.Reviews[0].Findings) != 2 {
		t.Fatalf("ls --repo --branch work = %v, want #%d with 2 findings", ls.Reviews, r1.Id)
	}
	c.ok(ls, "review", "ls", "--repo", r2.Repo, "--branch", "other-branch")
	if len(ls.Reviews) != 1 || ls.Reviews[0].Id != r2.Id {
		t.Fatalf("ls --repo --branch other-branch = %v, want #%d", ls.Reviews, r2.Id)
	}
}
