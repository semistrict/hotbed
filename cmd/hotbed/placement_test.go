package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/fake"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/sysinfo"
	"github.com/semistrict/hotbed/internal/worker"
)

// load sets how busy each node's CPUs are, by host name, and has every
// running node report it.
func (c *cluster) load(busy map[string]float64) {
	c.t.Helper()
	for _, nd := range c.nodes {
		if nd.halted.Load() {
			continue
		}
		nd.system.SetCPU(sysinfo.CPUShare{Busy: busy[nd.peer.Hostname]})
		nd.eng().Sample()
		if err := worker.HeartbeatOnce(c.t.Context(), nd.eng(), nd.cluster, c.id, nil); err != nil {
			c.t.Fatal(err)
		}
	}
}

// ranOn runs args in session s from the current directory and says which
// node it ran on, failing unless it printed want.
func (c *cluster) ranOn(s, want string, args ...string) (node, stderr string) {
	c.t.Helper()
	code, out, errOut := c.hotbed(append([]string{"run", "-s", s, "-r", "app"}, args...)...)
	if code != 0 || out != want {
		c.t.Fatalf("run %v: exit %d, stdout %q (want %q), stderr %q", args, code, out, want, errOut)
	}
	node = runningNode(errOut)
	if node == "" {
		c.t.Fatalf("run %v said nowhere where it ran: %q", args, errOut)
	}
	return node, errOut
}

// Slow startup and sync progress can also say "on HOST". Only the
// command announcement tells us where the run actually started.
var runningOn = regexp.MustCompile(`(?m)^hotbed: \S+(?: \(.*\))? running in (?:throwaway workspace )?\S+ on (\S+) \(`)

func runningNode(stderr string) string {
	if m := runningOn.FindStringSubmatch(stderr); m != nil {
		return m[1]
	}
	return ""
}

// In this two-node fixture mini can start before or after the controller
// sends a backup request to asahimbp (#17901). Both record the same winner.
func leastCostMini(reason string) bool {
	return reason == "the least costly node" || reason == "the least costly node (raced asahimbp)"
}

func TestPlacementDiagnostics(t *testing.T) {
	t.Parallel()
	const progress = "hotbed: waiting for workspace abc on mini...\n"
	for _, where := range []string{"abc", "throwaway workspace abc"} {
		if got := runningNode(progress + "hotbed: xyz running in " + where + " on asahimbp (hotbed stop -s s xyz)\n"); got != "asahimbp" {
			t.Errorf("run on %s reported %q", where, got)
		}
	}
	if runningNode(progress) != "" {
		t.Error("progress alone reported a placement")
	}
	for reason, want := range map[string]bool{
		"the least costly node":                  true,
		"the least costly node (raced asahimbp)": true,
		"the least costly node (raced mini)":     false,
		"explicit node":                          false,
	} {
		if leastCostMini(reason) != want {
			t.Errorf("unexpected classification for %q", reason)
		}
	}
}

// newMixedArchFleet starts a 2-node cluster where asahimbp is arm64 and mini is amd64.
func newMixedArchFleet(t *testing.T) *cluster {
	t.Helper()
	return newFleetWith(t, 2, clusterOpts{engine: []func(*worker.EngineConfig){func(cfg *worker.EngineConfig) {
		if cfg.Host == "mini" {
			cfg.System.(*fake.System).Arch = "amd64"
		}
	}}})
}

// Each run goes where the controller places it: the session keeps its
// workspace while its node is not much busier than another, and gets one
// on another node, with the checkout synced there, when it is.
func TestRunsArePlacedByLoad(t *testing.T) {
	t.Parallel()
	c := newMixedArchFleet(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "keen-gnu"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	c.chdir(agent)
	write(t, filepath.Join(agent, "src/lib.txt"), "edited\n")

	// Neither node has a base yet: the idle one takes the run.
	c.load(map[string]float64{"asahimbp": 0.95})
	if node, _ := c.ranOn(S, "edited\n", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Fatalf("first run went to %s, want mini, the idle node", node)
	}

	// mini somewhat busier than the idle asahimbp, which has no base: the
	// session stays.
	c.load(map[string]float64{"mini": 0.4})
	if node, _ := c.ranOn(S, "edited\n", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Fatalf("run went to %s, want mini, where the session's workspace is", node)
	}

	// mini saturated: the run moves, and the checkout's edits go with it.
	c.load(map[string]float64{"mini": 1})
	write(t, filepath.Join(agent, "src/lib.txt"), "moved\n")
	node, stderr := c.ranOn(S, "moved\n", "--", "cat", "src/lib.txt")
	if node != "asahimbp" || !strings.Contains(stderr, "synced 1 changed files") {
		t.Fatalf("run went to %s (stderr %q), want asahimbp with the checkout synced", node, stderr)
	}

	// The session now has a workspace on each, which workspace commands
	// tell apart by node.
	ls := &pb.ListWorkspacesResponse{}
	c.ok(ls, "workspace", "ls", "-s", S)
	var nodes []string
	for _, w := range ls.Workspaces {
		nodes = append(nodes, w.Node)
	}
	slices.Sort(nodes)
	if !slices.Equal(nodes, []string{"asahimbp", "mini"}) {
		t.Fatalf("workspaces on %v, want asahimbp and mini", nodes)
	}
	if _, e := c.fails("workspace", "show", "-s", S); e.Code != api.CodeConflict || e.Message != "session keen-gnu has workspaces on mini, asahimbp" {
		t.Errorf("workspace show with two: %+v", e)
	}
	// File/download commands default to the most recently active workspace
	// instead of failing with CONFLICT when a session has workspaces on several nodes.
	dlDest := filepath.Join(t.TempDir(), "lib.txt")
	code, _, dlErr := c.hotbed("workspace", "download", "-s", S, "src/lib.txt", "-o", dlDest)
	if code != 0 {
		t.Fatalf("workspace download with two workspaces: exit %d stderr=%q", code, dlErr)
	}
	if !strings.Contains(dlErr, "using most recently active") {
		t.Errorf("expected most-recently-active notice on stderr, got %q", dlErr)
	}
	if b, err := os.ReadFile(dlDest); err != nil || string(b) != "moved\n" {
		t.Errorf("downloaded file from most recent workspace = %q (%v), want moved\\n", b, err)
	}
	shown := &pb.Workspace{}
	c.ok(shown, "workspace", "show", "-s", S, "--node", "mini")
	if shown.Node != "mini" {
		t.Errorf("workspace show --node mini = %v", shown)
	}

	// Restrictions narrow where the run may go, whatever the load.
	if node, _ := c.ranOn(S, "moved\n", "--arch", "amd64", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Errorf("--arch amd64 ran on %s, want mini", node)
	}
	if node, stderr := c.ranOn(S, "moved\n", "--node", "mini", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Errorf("--node mini ran on %s, want mini", node)
	} else if !strings.Contains(stderr, "discouraged") {
		t.Errorf("--node mini stderr missing discouragement warning: %q", stderr)
	}
	if _, e := c.fails("run", "-s", S, "-r", "app", "--node", "nowhere", "--", "true"); e.Code != api.CodeInvalidArgs || e.Message != "no node is called nowhere" {
		t.Errorf("--node nowhere: %+v", e)
	}

	// -w keeps a run in one of the session's workspaces, as a run that
	// fetches what an earlier one wrote needs: here mini's, though mini is
	// saturated and placement alone sends runs to asahimbp (a cladefs test
	// run's results fetch once went to the session's workspace on another
	// node, finding nothing).
	if node, _ := c.ranOn(S, "moved\n", "--", "cat", "src/lib.txt"); node != "asahimbp" {
		t.Fatalf("with mini saturated a run went to %s, want asahimbp (else -w proves nothing)", node)
	}
	var miniWS string
	for _, w := range ls.Workspaces {
		if w.Node == "mini" {
			miniWS = w.Id
		}
	}
	if node, stderr := c.ranOn(S, "moved\n", "-w", miniWS, "--", "cat", "src/lib.txt"); node != "mini" {
		t.Errorf("-w %s ran on %s, want mini", miniWS, node)
	} else if strings.Contains(stderr, "discouraged") {
		t.Errorf("-w warned as --node does: %q", stderr)
	}
	if _, e := c.fails("run", "-s", S, "-r", "app", "-w", "nope", "--", "true"); e.Code != api.CodeNotFound || e.Message != "session keen-gnu has no workspace nope" {
		t.Errorf("-w nope: %+v", e)
	}
	if _, e := c.fails("run", "-s", S, "-r", "app", "-w", miniWS, "--node", "asahimbp", "--", "true"); e.Code != api.CodeInvalidArgs {
		t.Errorf("-w on mini with --node asahimbp: %+v", e)
	}

	// The checkout goes to every workspace the session has.
	write(t, filepath.Join(agent, "src/lib.txt"), "everywhere\n")
	synced := syncResult{}
	c.ok(&synced, "sync", "-s", S)
	if len(synced.Synced) != 2 {
		t.Errorf("sync = %+v, want both workspaces", synced)
	}
}

// A run that syncs no checkout stays in the session's workspace however
// busy its node: what earlier runs changed there lives only there.
func TestRunWithoutACheckoutStaysInItsWorkspace(t *testing.T) {
	t.Parallel()
	c := newMixedArchFleet(t)
	c.addRepo(upstream(t))
	const S = "calm-elk"
	c.ok(nil, "session", "start", S)
	c.load(map[string]float64{"mini": 0.9})
	if node, _ := c.ranOn(S, "", "-d", "write remote edit", "--", "sh", "-c", "echo remote > src/lib.txt"); node != "asahimbp" {
		t.Fatalf("first run went to %s, want asahimbp, the idle node", node)
	}
	c.load(map[string]float64{"asahimbp": 1})
	if node, _ := c.ranOn(S, "remote\n", "--", "cat", "src/lib.txt"); node != "asahimbp" {
		t.Fatalf("run without a checkout went to %s, want asahimbp, where its edit is", node)
	}
	// With its workspace's node offline, it waits rather than lose the edit.
	c.nodes[0].halt()
	c.clock.advance(time.Minute)
	c.load(map[string]float64{})
	if _, e := c.fails("run", "-s", S, "-r", "app", "--", "true"); e.Code != api.CodeWorkerUnreachable || !e.Retryable || e.Message != "the run syncs no checkout, so it runs only in the session's workspace of the repo, and no node with one can take it: asahimbp is offline" {
		t.Errorf("run with its workspace's node offline: %+v", e)
	}
	// Narrowed to where it has no workspace, it gets a fresh one there.
	if node, _ := c.ranOn(S, "base\n", "--arch", "amd64", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Errorf("--arch amd64 without a checkout ran on %s", node)
	}
}

// A node that cannot make the workspace now is passed over: the run goes to
// the next node placement picks.
func TestRunPassesOverANodeThatCannotTakeIt(t *testing.T) {
	t.Parallel()
	c := newMixedArchFleet(t)
	c.addRepo(upstream(t))
	const S = "wary-ibis"
	c.ok(nil, "session", "start", S)
	c.load(map[string]float64{"mini": 0.9})
	c.nodes[0].cut.Store(true) // asahimbp, the idle one, out of the controller's reach
	if node, _ := c.ranOn(S, "base\n", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Fatalf("run went to %s, want mini, the one node the controller reaches", node)
	}
	// With nothing else left, the run fails as that node did.
	if _, e := c.fails("run", "-s", S, "-r", "app", "--arch", "arm64", "--no-sync", "--", "true"); e.Code != api.CodeWorkerUnreachable || !e.Retryable {
		t.Errorf("run constrained to the cut-off node's arch: %+v", e)
	}
}

// Each command carries the placement decision that put it on its node — both
// what the caller asked for (--node, --arch, --mem, --fork, --no-sync, or any node)
// and every candidate node weighed — through live state and ended history.
func TestCommandRecordsPlacementDecisionAndRequirements(t *testing.T) {
	t.Parallel()
	c := newMixedArchFleet(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "clear-owl"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	c.chdir(agent)

	if _, e := c.fails("run", "-s", S, "-r", "app", "--kvm", "--runtime", "host", "--", "true"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "--kvm") {
		t.Fatalf("host KVM: %v", e)
	}
	if _, e := c.fails("run", "-s", S, "-r", "app", "--kvm", "--node", "mini", "--", "true"); !strings.Contains(e.Message, "--kvm") {
		t.Fatalf("missing nested KVM: %v", e)
	}
	c.load(map[string]float64{"asahimbp": 0.9})
	// Unconstrained run: picks mini (idle), records empty Placement request.
	if node, _ := c.ranOn(S, "base\n", "--", "cat", "src/lib.txt"); node != "mini" {
		t.Fatalf("unconstrained run went to %s, want mini", node)
	}
	// Constrained + fork + mem estimate run: goes to asahimbp despite load, records constraints.
	if node, _ := c.ranOn(S, "base\n", "--arch", "arm64", "--mem", "1G", "--fork", "--", "cat", "src/lib.txt"); node != "asahimbp" {
		t.Fatalf("constrained run went to %s, want asahimbp", node)
	}
	// Explicitly pinned --node run: goes to asahimbp despite load, records --node and reason.
	if node, stderr := c.ranOn(S, "base\n", "--node", "asahimbp", "--fork", "--", "cat", "src/lib.txt"); node != "asahimbp" {
		t.Fatalf("pinned run went to %s, want asahimbp", node)
	} else if !strings.Contains(stderr, "discouraged") {
		t.Errorf("pinned run stderr missing discouragement warning: %q", stderr)
	}

	ps := &pb.ListCommandsResponse{}
	c.ok(ps, "ps", "-s", S, "-e")
	if len(ps.Commands) != 3 {
		t.Fatalf("ps -e returned %d commands, want 3", len(ps.Commands))
	}
	auto := ps.Commands[0].GetPlacement()
	if auto == nil || auto.GetHostname() != "mini" || !leastCostMini(auto.GetReason()) {
		t.Fatalf("unconstrained command placement = %+v, want mini / least costly", auto)
	}
	if auto.GetRequest() == nil || auto.GetRequest().GetNode() != "" || auto.GetRequest().GetArch() != "" || auto.GetNoSync() || auto.GetThrowaway() {
		t.Errorf("unconstrained command request = %+v, noSync=%v throwaway=%v", auto.GetRequest(), auto.GetNoSync(), auto.GetThrowaway())
	}
	if len(auto.GetCandidates()) != 2 {
		t.Errorf("unconstrained candidates = %d, want 2", len(auto.GetCandidates()))
	}

	constrained := ps.Commands[1].GetPlacement()
	if constrained == nil || constrained.GetHostname() != "asahimbp" || constrained.GetReason() != "the least costly node" {
		t.Fatalf("constrained command placement = %+v, want asahimbp / least costly", constrained)
	}
	if constrained.GetRequest().GetArch() != "arm64" || constrained.GetRequest().GetMemoryEstimateBytes() != 1<<30 || !constrained.GetThrowaway() || constrained.GetNoSync() {
		t.Errorf("constrained command request = %+v, noSync=%v throwaway=%v", constrained.GetRequest(), constrained.GetNoSync(), constrained.GetThrowaway())
	}

	pinned := ps.Commands[2].GetPlacement()
	if pinned == nil || pinned.GetHostname() != "asahimbp" || pinned.GetReason() != "the node asked for" {
		t.Fatalf("pinned command placement = %+v, want asahimbp / the node asked for", pinned)
	}
	if pinned.GetRequest().GetNode() != "asahimbp" || !pinned.GetThrowaway() || pinned.GetNoSync() {
		t.Errorf("pinned command request = %+v, noSync=%v throwaway=%v", pinned.GetRequest(), pinned.GetNoSync(), pinned.GetThrowaway())
	}

	// Plain-text `hotbed placements` shows requested requirements on each line.
	code, out, errOut := c.hotbed("placements", "--session", S)
	if code != 0 {
		t.Fatalf("placements: exit %d, stderr %q", code, errOut)
	}
	// By the third run the forks before it were released, saying what disk
	// they held: the project's estimate, under 1 MiB of the fake base's files.
	est := pinned.GetRequest().GetDiskEstimateBytes()
	if est <= 0 || est >= 1<<20 {
		t.Fatalf("the pinned run's placement expects a new workspace to need %d bytes, want the earlier forks' few KiB", est)
	}
	if !strings.Contains(out, "[any node]") || !strings.Contains(out, "[--arch arm64 --mem 1.0 GiB --fork]") || !strings.Contains(out, fmt.Sprintf("[--node asahimbp disk ~%d B --fork]", est)) {
		t.Errorf("placements output missing request summary:\n%s", out)
	}
}

func TestRunHelpDiscouragesNodeFlag(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	code, out, stderr := c.hotbed("--help")
	if code != 0 {
		t.Fatalf("--help: exit %d, stderr %q", code, stderr)
	}
	help := out + stderr
	lines := strings.Split(help, "\n")
	foundRun := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "run" || strings.HasPrefix(trimmed, "run  ") {
			foundRun = true
			var block strings.Builder
			block.WriteString(line)
			block.WriteByte('\n')
			for j := i + 1; j < len(lines) && strings.HasPrefix(lines[j], "    "); j++ {
				block.WriteString(lines[j])
				block.WriteByte('\n')
			}
			desc := block.String()
			if strings.Contains(desc, "--node") {
				t.Errorf("top-level help for run should not advertise discouraged --node flag: %q", desc)
			}
			if !strings.Contains(desc, "--arch") || !strings.Contains(desc, "--runtime") {
				t.Errorf("top-level help for run should mention --arch and --runtime: %q", desc)
			}
		}
	}
	if !foundRun {
		t.Errorf("top-level --help did not contain run summary:\n%s", help)
	}
	code, runOut, runErr := c.hotbed("run", "--help")
	if code != 0 {
		t.Fatalf("run --help: exit %d, stderr %q", code, runErr)
	}
	runHelp := runOut + runErr
	if !strings.Contains(runHelp, "--node") || !strings.Contains(runHelp, "discouraged") {
		t.Errorf("run --help should document --node as discouraged:\n%s", runHelp)
	}
	code, schedOut, schedErr := c.hotbed("schedule", "add", "--help")
	if code != 0 {
		t.Fatalf("schedule add --help: exit %d, stderr %q", code, schedErr)
	}
	schedHelp := schedOut + schedErr
	if !strings.Contains(schedHelp, "--node") || !strings.Contains(schedHelp, "discouraged") {
		t.Errorf("schedule add --help should document --node as discouraged:\n%s", schedHelp)
	}
}

// When all eligible hosts are holding work, an unconstrained run queues at the
// controller instead of committing to one full host's local queue, and runs on
// whichever eligible host frees up first.
func TestRunWaitsAtControllerAndTakesFirstHostWithCapacity(t *testing.T) {
	t.Parallel()
	workerClock := &clock{}
	c := newFleetWith(t, 2, clusterOpts{engine: []func(*worker.EngineConfig){func(cfg *worker.EngineConfig) {
		cfg.Now = workerClock.Now
	}}})
	origin := upstream(t)
	c.addRepo(origin)
	const S = "late-fox"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	c.chdir(agent)

	// Both nodes hold new work; mini looks slightly busier than asahimbp, so
	// eager placement would have locked the run onto asahimbp.
	c.nodes[0].system.SetCPUPressure(75) // asahimbp
	c.nodes[1].system.SetCPUPressure(75) // mini
	c.load(map[string]float64{"asahimbp": 0.2, "mini": 0.8})

	var stdout, stderr syncBuffer
	d := c.cli
	d.stdin = strings.NewReader("")
	d.stdout = &stdout
	d.stderr = &stderr
	createStarted := make(chan struct{})
	var markCreate sync.Once
	baseTransport := d.stream.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	streamCopy := *d.stream
	streamCopy.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/CreateWorkspace") {
			markCreate.Do(func() { close(createStarted) })
		}
		return baseTransport.RoundTrip(req)
	})
	d.stream = &streamCopy

	done := make(chan int, 1)
	go func() {
		done <- run(t.Context(), []string{"run", "-s", S, "-r", "app", "--", "cat", "src/lib.txt"}, d)
	}()

	// Wait until hotbed run has actually sent CreateWorkspace (past local git
	// setup), then verify it stays waiting at the controller while both nodes
	// hold work and neither worker gets a queued command.
	select {
	case <-createStarted:
	case code := <-done:
		t.Fatalf("run returned before CreateWorkspace while both nodes were holding: exit %d out=%q stderr=%q", code, stdout.String(), stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for CreateWorkspace request (stderr=%q)", stderr.String())
	}
	time.Sleep(250 * time.Millisecond)
	select {
	case code := <-done:
		t.Fatalf("run returned while both nodes were holding: exit %d out=%q stderr=%q", code, stdout.String(), stderr.String())
	default:
	}
	ps := &pb.ListCommandsResponse{}
	c.ok(ps, "ps", "-s", S)
	if len(ps.Commands) != 0 {
		t.Fatalf("commands queued on workers while all nodes full = %+v, want none (late binding)", ps.Commands)
	}

	// Release ONLY mini's hold while keeping asahimbp holding: mini must win.
	c.nodes[1].system.SetCPUPressure(0)
	workerClock.advance(31 * time.Second)
	c.load(map[string]float64{"asahimbp": 0.2, "mini": 0.1})

	code := <-done
	if code != 0 || stdout.String() != "base\n" {
		t.Fatalf("run after mini freed up: exit %d out=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), " on mini ") {
		t.Fatalf("run went elsewhere (stderr=%q), want mini (the first host to free up)", stderr.String())
	}
	var hist pb.ListCommandsResponse
	c.ok(&hist, "ps", "-s", S, "-e")
	if len(hist.Commands) != 1 || hist.Commands[0].GetPlacement().GetHostname() != "mini" {
		t.Fatalf("history placement = %+v, want mini", hist.Commands)
	}
	if got := hist.Commands[0].GetPlacement().GetReason(); !strings.Contains(got, "for capacity") {
		t.Errorf("placement reason = %q, want wait-for-capacity note", got)
	}
}

// When two similarly-loaded eligible hosts need a new workspace, the controller
// races workspace creation across both, uses the first ready winner, and
// releases the losing workspace.
func TestRunRacesWorkspaceCreationAcrossTwoHosts(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 2) // asahimbp and mini, both idle (equal cost)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "race-jay"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	c.chdir(agent)

	// Stall asahimbp's CreateWorkspace so mini wins the 2-host race without
	// waiting on asahimbp.
	gate := make(chan struct{})
	c.nodes[0].createGate.Store(&gate)
	openGate := sync.OnceFunc(func() {
		close(gate)
		c.nodes[0].createGate.Store(nil)
	})
	defer openGate()

	node, stderr := c.ranOn(S, "base\n", "--", "cat", "src/lib.txt")
	if node != "mini" {
		t.Fatalf("raced run went to %s (stderr=%q), want mini to beat stalled asahimbp", node, stderr)
	}

	var hist pb.ListCommandsResponse
	c.ok(&hist, "ps", "-s", S, "-e")
	if len(hist.Commands) != 1 {
		t.Fatalf("ps -e = %d commands, want 1", len(hist.Commands))
	}
	pl := hist.Commands[0].GetPlacement()
	if pl.GetHostname() != "mini" || !strings.Contains(pl.GetReason(), "won workspace race against asahimbp") {
		t.Errorf("raced command placement = %+v, want mini winning race against asahimbp", pl)
	}

	// Unblock asahimbp and confirm the losing workspace is cleanly released.
	openGate()
	c.eventually("losing raced workspace on asahimbp to be released", func() bool {
		ls := &pb.ListWorkspacesResponse{}
		c.ok(ls, "workspace", "ls", "-s", S)
		return len(ls.Workspaces) == 1 && ls.Workspaces[0].Node == "mini"
	})
}

// Regression test for board 16187: --runtime host is accepted by CLI placement
// flags, routes to a worker advertising host runtime, syncs dirty checkouts,
// executes natively, keeps host workspaces distinct from default workspaces,
// and rejects VM/capture-only flags up front.
func TestRunRuntimeHostSyncAndFlagValidation(t *testing.T) {
	t.Parallel()
	c := newFleetWith(t, 2, clusterOpts{engine: []func(*worker.EngineConfig){
		func(cfg *worker.EngineConfig) {
			if cfg.Host == "mini" {
				cfg.EnableNativeHost = true
			} else {
				cfg.DisableNativeHost = true
			}
		},
	}})
	origin := upstream(t)
	c.addRepo(origin)
	const S = "host-owl"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	if err := os.WriteFile(filepath.Join(agent, "src", "lib.txt"), []byte("dirty-host-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.chdir(agent)

	// Incompatible flags with --runtime host fail cleanly up front.
	for _, bad := range [][]string{
		{"run", "-s", S, "--runtime", "host", "--vm-cpus", "2", "--", "true"},
		{"run", "-s", S, "--runtime", "host", "--capture-base", "--", "true"},
		{"run", "-s", S, "--runtime", "host", "--from-snapshot", "snap-1", "--", "true"},
	} {
		code, _, stderr := c.hotbed(bad...)
		if code == 0 {
			t.Fatalf("hotbed %v unexpectedly succeeded", bad)
		}
		if !strings.Contains(stderr, "host") {
			t.Errorf("hotbed %v stderr = %q, want mention of host runtime", bad, stderr)
		}
	}

	// Run on --runtime host: lands on mini (the node with EnableNativeHost),
	// syncs dirty edit, and executes natively.
	code, out, stderr := c.hotbed("run", "-s", S, "--runtime", "host", "--", "cat", "src/lib.txt")
	if code != 0 || out != "dirty-host-edit\n" {
		t.Fatalf("run --runtime host: exit %d, out=%q, stderr=%q", code, out, stderr)
	}

	ls := &pb.ListWorkspacesResponse{}
	c.ok(ls, "workspace", "ls", "-s", S)
	if len(ls.Workspaces) != 1 || ls.Workspaces[0].Runtime != "host" || ls.Workspaces[0].Node != "mini" {
		t.Fatalf("workspaces after host run = %+v, want single host workspace on mini", ls.Workspaces)
	}
	hostWS := ls.Workspaces[0].Id

	// Subsequent -w <hostWS> reuses the host workspace even without repeating --runtime host.
	code, out, stderr = c.hotbed("run", "-s", S, "-w", hostWS, "--", "cat", "src/lib.txt")
	if code != 0 || out != "dirty-host-edit\n" {
		t.Fatalf("run -w %s: exit %d, out=%q, stderr=%q", hostWS, code, out, stderr)
	}

	// A default run (no --runtime) must NOT reuse the host workspace.
	code, out, stderr = c.hotbed("run", "-s", S, "--", "cat", "src/lib.txt")
	if code != 0 || out != "dirty-host-edit\n" {
		t.Fatalf("default run after host run: exit %d, out=%q, stderr=%q", code, out, stderr)
	}
	ls2 := &pb.ListWorkspacesResponse{}
	c.ok(ls2, "workspace", "ls", "-s", S)
	if len(ls2.Workspaces) != 2 {
		t.Fatalf("workspaces after default run = %+v, want 2 (host + default)", ls2.Workspaces)
	}
}
