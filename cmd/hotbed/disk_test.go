package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// forkDiskPeak runs a fork in session s that leaves 3 MiB behind, and says
// the most disk its workspace held, as its node said once it released it:
// what the project's next workspaces are expected to need.
func (c *cluster) forkDiskPeak(s string) int64 {
	c.t.Helper()
	code, _, stderr := c.hotbed("run", "-s", s, "-r", "app", "--fork", "-d", "write 3 MiB file", "--", "sh", "-c", "head -c 3145728 /dev/zero > big")
	if code != 0 {
		c.t.Fatalf("run --fork: exit %d, stderr %q", code, stderr)
	}
	m := regexp.MustCompile(`running in throwaway workspace (\S+) on (\S+)`).FindStringSubmatch(stderr)
	if m == nil {
		c.t.Fatalf("run --fork said %q; want the throwaway workspace it ran in", stderr)
	}
	i := slices.IndexFunc(c.nodes, func(nd *node) bool { return nd.peer.Hostname == m[2] })
	var peak int64
	c.eventually("the fork's workspace to be released", func() bool {
		w, err := c.nodes[i].eng().Workspace(m[1])
		if err != nil || w.State != pb.WorkspaceState_WORKSPACE_STATE_RELEASED {
			return false
		}
		peak = w.DiskPeakBytes
		return true
	})
	if peak < 3<<20 {
		c.t.Fatalf("the fork's workspace held at most %d bytes, want the 3 MiB it left behind and more", peak)
	}
	return peak
}

// A run's new workspace goes to a node with the disk for it (issues 42 and
// 44): as much as its project's earlier workspaces held, learned as they
// are released. A node keeps what it has given a workspace to grow into, so
// the next fork goes elsewhere once the first took its room, rather than
// wait there for disk until the queue limit cancels it, or start a build
// that runs out of disk midway.
func TestForksGoWhereTheirWorkspaceHasDisk(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini
	c.addRepo(upstream(t))
	const S = "disk-elk"
	c.ok(nil, "session", "start", S)
	peak := c.forkDiskPeak(S)

	// mini, the idler, has room for one such workspace, not two.
	mini := c.nodes[1]
	mini.store.SetSpace(100<<30, 5<<30+peak*3/2)
	mini.eng().MeasureDisk(t.Context())
	c.load(map[string]float64{"asahimbp": 0.9})

	var first, second pb.Command
	c.ok(&first, "run", "-s", S, "-r", "app", "--fork", "--detach", "-d", "test job", "--mem", "1G", "--", "sleep", "60")
	if got := first.GetPlacement().GetRequest().GetDiskEstimateBytes(); got != peak {
		t.Errorf("the first fork's placement expects its workspace to need %d bytes, want %d", got, peak)
	}
	if first.GetPlacement().GetHostname() != "mini" {
		t.Fatalf("the first fork went to %s, want mini: %v", first.GetPlacement().GetHostname(), first.GetPlacement())
	}
	c.heartbeat()
	c.ok(&second, "run", "-s", S, "-r", "app", "--fork", "--detach", "-d", "test job", "--mem", "1G", "--", "sleep", "60")
	d := second.GetPlacement()
	if d.GetHostname() != "asahimbp" {
		t.Fatalf("the second fork went to %s, want asahimbp, mini having kept its room for the first: %v", d.GetHostname(), d)
	}
	i := slices.IndexFunc(d.GetCandidates(), func(pc *pb.PlacementCandidate) bool { return pc.Hostname == "mini" })
	if i < 0 || !slices.ContainsFunc(d.Candidates[i].Parts, func(p *pb.CostPart) bool { return p.Name == "disk" }) {
		t.Errorf("the second fork's placement weighed mini %v, want it short of disk", d.GetCandidates())
	}
	c.ok(nil, "stop", "-s", S, first.Id)
	c.ok(nil, "stop", "-s", S, second.Id)
}

// A node whose disk ran short since its last heartbeat refuses a new
// workspace, and the controller places the run on another node, not to wait
// there for disk until the queue limit cancels it (issue 42).
func TestANodeShortOfDiskPassesAForkOn(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini
	c.addRepo(upstream(t))
	const S = "disk-owl"
	c.ok(nil, "session", "start", S)
	c.load(map[string]float64{"asahimbp": 0.9})

	// mini, the idler, fills its disk just as the controller asks it for the
	// workspace: under the 5% it keeps free.
	mini := c.nodes[1]
	hook := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/CreateWorkspace") {
				mini.store.SetSpace(100<<30, 4<<30)
				mini.eng().MeasureDisk(r.Context())
			}
			next.ServeHTTP(w, r)
		})
	}
	mini.tunnelHook.Store(&hook)

	var cmd pb.Command
	c.ok(&cmd, "run", "-s", S, "-r", "app", "--fork", "--detach", "-d", "test job", "--mem", "1G", "--", "sleep", "60")
	if got := cmd.GetPlacement().GetHostname(); got != "asahimbp" {
		t.Fatalf("the fork went to %s, want asahimbp: mini had no disk for it", got)
	}
	c.ok(nil, "stop", "-s", S, cmd.Id)
}

// A run every node refused for want of disk waits at the controller, not
// failed, until a node has room for it (issue 42).
func TestAForkEveryNodeRefusedWaitsForRoom(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini
	c.addRepo(upstream(t))
	const S = "disk-yak"
	c.ok(nil, "session", "start", S)

	// Each node fills its disk the first time the controller asks it for a
	// workspace: under the 5% it keeps free.
	var asked sync.WaitGroup
	for _, nd := range c.nodes {
		asked.Add(1)
		var once sync.Once
		hook := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/CreateWorkspace") {
					once.Do(func() {
						nd.store.SetSpace(100<<30, 4<<30)
						nd.eng().MeasureDisk(r.Context())
						asked.Done()
					})
				}
				next.ServeHTTP(w, r)
			})
		}
		nd.tunnelHook.Store(&hook)
	}

	type result struct {
		code           int
		stdout, stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, out, stderr := c.hotbed("--json", "run", "-s", S, "-r", "app", "--fork", "--detach", "-d", "test job", "--mem", "1G", "--", "sleep", "60")
		done <- result{code, out, stderr}
	}()
	asked.Wait()
	select {
	case r := <-done:
		t.Fatalf("with no node having room, the run ended: exit %d, stderr %q; want it to wait", r.code, r.stderr)
	default:
	}

	// mini frees its disk: the run goes there.
	mini := c.nodes[1]
	mini.store.SetSpace(100<<30, 60<<30)
	mini.eng().MeasureDisk(t.Context())
	c.heartbeat()
	r := <-done
	if r.code != 0 {
		t.Fatalf("run once mini had room: exit %d, stderr %q", r.code, r.stderr)
	}
	var out output
	var cmd pb.Command
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("run said %q: %v", r.stdout, err)
	}
	if err := protojson.Unmarshal(out.Data, &cmd); err != nil {
		t.Fatal(err)
	}
	if got := cmd.GetPlacement().GetHostname(); got != "mini" {
		t.Errorf("the fork went to %s, want mini, the node that freed its disk", got)
	}
	c.ok(nil, "stop", "-s", S, cmd.Id)
}
