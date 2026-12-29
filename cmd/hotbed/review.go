package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/apicmd"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gitops"
	"github.com/semistrict/hotbed/internal/walkthrough"
)

// Reviews of an exact version by reviewer agents: the review commands are
// hotbed.proto's (ReviewService); these are the hooks they name, what they
// need of this checkout and this machine.

// gitEmptyTreeSHA is git's well-known empty tree object hash, used to produce
// a unified diff for --whole reviews where base is empty.
const gitEmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// BuildWalkthrough compiles a ReviewWalkthrough locally from the review's
// pinned base..head git diff in this checkout, using one of --plan/--plan-file,
// --from-commits, or --from-diff.
func (h cliHooks) BuildWalkthrough(ctx context.Context, _ *apicmd.Call, req *pb.SetWalkthroughRequest) error {
	if req.SessionId == "" {
		return api.Errorf(api.CodeInvalidArgs, "name the session making the change").
			WithSuggestion("run hotbed session start, set HOTBED_SESSION, or pass -s SESSION")
	}
	hasPlan := strings.TrimSpace(req.Plan) != ""
	modes := 0
	if hasPlan {
		modes++
	}
	if req.FromCommits {
		modes++
	}
	if req.FromDiff {
		modes++
	}
	if modes > 1 {
		return api.Errorf(api.CodeInvalidArgs, "give only one of --plan/--plan-file, --from-commits, or --from-diff")
	}
	if modes == 0 {
		if req.Walkthrough != nil {
			return nil
		}
		return api.Errorf(api.CodeInvalidArgs, "walkthrough requires --plan/--plan-file, --from-commits, or --from-diff").
			WithSuggestion(fmt.Sprintf("hotbed review walkthrough %d --from-commits (or --from-diff / --plan-file plan.json)", req.ReviewId))
	}

	rev, err := h.reviews.GetReview(ctx, &pb.GetReviewRequest{Id: req.ReviewId})
	if err != nil {
		return err
	}
	root, err := h.checkoutRoot(ctx)
	if err != nil {
		return api.Errorf(api.CodeInvalidArgs, "building a walkthrough needs the git checkout holding %s", rev.Head).
			WithSuggestion("run hotbed review walkthrough in the reviewed checkout")
	}
	g := gitops.Git{Dir: root}
	baseRef := rev.Base
	if baseRef == "" {
		baseRef = gitEmptyTreeSHA
	}
	rawDiff, err := g.Raw(ctx, "diff", "-U3", "--no-color", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", baseRef, rev.Head)
	if err != nil {
		return api.Errorf(api.CodeInvalidArgs, "could not extract git diff %s..%s: %v", baseRef, rev.Head, err).
			WithSuggestion("ensure this checkout holds the commits pinned by the review")
	}
	parsed := walkthrough.ParseUnifiedDiff(rawDiff)

	switch {
	case req.FromDiff:
		req.Walkthrough = walkthrough.BuildFromDiff(parsed, req.ReviewId, rev.Title, rev.Base, rev.Head)
		return nil

	case req.FromCommits:
		var commits []walkthrough.CommitDiff
		if rev.Base != "" {
			revList, err := g.Run(ctx, "rev-list", "--reverse", "--first-parent", rev.Base+".."+rev.Head)
			if err != nil {
				return api.Errorf(api.CodeInvalidArgs, "could not list commits %s..%s: %v", rev.Base, rev.Head, err)
			}
			for _, sha := range strings.Fields(revList) {
				meta, err := g.Raw(ctx, "show", "-s", "--format=%s%x00%b", sha)
				if err != nil {
					return api.Errorf(api.CodeInvalidArgs, "could not read commit %s: %v", sha, err)
				}
				subj, body, _ := strings.Cut(meta, "\x00")
				cdiff, err := g.Raw(ctx, "diff-tree", "--first-parent", "-m", "-p", "--no-commit-id", "--root", "-U3", "--no-color", "--no-ext-diff", "--src-prefix=a/", "--dst-prefix=b/", sha)
				if err != nil {
					return api.Errorf(api.CodeInvalidArgs, "could not diff commit %s: %v", sha, err)
				}
				commits = append(commits, walkthrough.CommitDiff{
					SHA:     sha,
					Subject: strings.TrimSpace(subj),
					Body:    strings.TrimSpace(body),
					Diff:    cdiff,
				})
			}
		}
		req.Walkthrough = walkthrough.BuildFromCommits(commits, parsed, req.ReviewId, rev.Title, rev.Base, rev.Head)
		return nil

	case hasPlan:
		plan, err := walkthrough.ParsePlan([]byte(req.Plan))
		if err != nil {
			return api.Errorf(api.CodeInvalidArgs, "%v", err)
		}
		wt, err := walkthrough.CompilePlan(parsed, plan, req.ReviewId, rev.Base, rev.Head)
		if err != nil {
			return api.Errorf(api.CodeInvalidArgs, "%v", err).
				WithSuggestion(fmt.Sprintf("run hotbed review walkthrough %d --from-diff --json to inspect exact hunk IDs and line counts", req.ReviewId))
		}
		req.Walkthrough = wt
		return nil
	}
	return nil
}

// BuildReviewBatch decodes --comments-json / --comments-file into
// SubmitReviewCommentsRequest.Comments before calling the controller.
func (cliHooks) BuildReviewBatch(_ context.Context, _ *apicmd.Call, req *pb.SubmitReviewCommentsRequest) error {
	raw := strings.TrimSpace(req.CommentsJson)
	if raw == "" {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return api.Errorf(api.CodeInvalidArgs, "--comments-json must be a JSON array of comments: %v", err)
	}
	u := protojson.UnmarshalOptions{DiscardUnknown: false}
	for i, item := range items {
		c := &pb.ReviewCommentInput{}
		if err := u.Unmarshal(item, c); err != nil {
			return api.Errorf(api.CodeInvalidArgs, "--comments-json[%d]: %v", i, err)
		}
		req.Comments = append(req.Comments, c)
	}
	req.CommentsJson = ""
	return nil
}

// Commit is the commit that fixed a finding, in full (fixingCommit).
func (h cliHooks) Commit(ctx context.Context, _ *apicmd.Call, text string) (string, error) {
	return h.fixingCommit(ctx, text)
}

// Where is a place a fix changed: PATH, PATH:LINE or PATH:LINE-END.
func (cliHooks) Where(_ context.Context, _ *apicmd.Call, text string) (*pb.Location, error) {
	return parseWhere(text)
}

// ResponsesCursor is where this machine last read a review's responses up
// to: 0, for every response, with --all or none read yet.
func (h cliHooks) ResponsesCursor(_ context.Context, _ *apicmd.Call, req *pb.ListResponsesRequest) (int64, error) {
	if req.All {
		return 0, nil
	}
	return h.responsesCursor(req.ReviewId).read()
}

// SaveResponsesCursor records how far the responses read go, once in hand,
// so the next read goes on from there. Failing to keep it fails nothing:
// the responses are read, and the next read repeats some.
func (h cliHooks) SaveResponsesCursor(_ context.Context, _ *apicmd.Call, req *pb.ListResponsesRequest, res *pb.ListResponsesResponse) error {
	cur := h.responsesCursor(req.ReviewId)
	read, err := cur.read()
	if err == nil && res.Cursor > read {
		err = cur.write(res.Cursor)
	}
	if err != nil {
		fmt.Fprintf(h.stderr, "hotbed: %v\n", err)
	}
	return nil
}

func (h cliHooks) responsesCursor(review int32) cursorFile {
	return cursorFile{
		path:       filepath.Join(h.cache, "reviews", strconv.Itoa(int(review))+".cursor"),
		label:      "responses cursor",
		suggestion: "delete the file to read every response again",
	}
}

// fixingCommit is ref in full: resolved in this checkout, or, outside one,
// as given.
func (h here) fixingCommit(ctx context.Context, ref string) (string, error) {
	root, err := h.checkoutRoot(ctx)
	if err != nil {
		return ref, nil // the controller holds it to a full commit
	}
	c, err := gitops.Git{Dir: root}.Run(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil || c == "" {
		return "", api.Errorf(api.CodeInvalidArgs, "%s is not a commit here", ref).WithSuggestion("pass --commit REF: the commit that fixed them")
	}
	return c, nil
}

// parseWhere is PATH, PATH:LINE or PATH:LINE-END.
func parseWhere(w string) (*pb.Location, error) {
	bad := api.Errorf(api.CodeInvalidArgs, "--where %q: give PATH, PATH:LINE or PATH:LINE-END", w)
	path, lines, hasLines := strings.Cut(w, ":")
	if path == "" {
		return nil, bad
	}
	l := &pb.Location{Path: path}
	if !hasLines {
		return l, nil
	}
	start, end, hasEnd := strings.Cut(lines, "-")
	n, err := strconv.ParseInt(start, 10, 32)
	if err != nil || n < 1 {
		return nil, bad
	}
	l.StartLine = int32(n)
	if hasEnd {
		m, err := strconv.ParseInt(end, 10, 32)
		if err != nil || m < n {
			return nil, bad
		}
		l.EndLine = int32(m)
	}
	return l, nil
}
