package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/semistrict/hotbed/internal/api"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestWorkspaceCommands(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "keen-lynx"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)
	write(t, filepath.Join(agent, "src/lib.txt"), "edited\n")
	write(t, filepath.Join(agent, "src/new.txt"), "new\n")
	c.chdir(agent)
	c.ok(nil, "run", "-s", S, "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "true")
	ws := &pb.Workspace{}
	c.ok(ws, "workspace", "show", "-s", S)

	// ls lists the session's workspaces; --all every session's.
	c.ok(nil, "session", "start", "calm-wren")
	other := c.workspace("calm-wren", nil)
	mine := &pb.ListWorkspacesResponse{}
	c.ok(mine, "workspace", "ls", "-s", S)
	if got := workspaceIDs(mine); !slices.Equal(got, []string{ws.Id}) {
		t.Errorf("workspace ls = %q, want [%s]", got, ws.Id)
	}
	all := &pb.ListWorkspacesResponse{}
	c.ok(all, "workspace", "ls", "--all")
	if got := workspaceIDs(all); !slices.Equal(got, []string{ws.Id, other.Id}) {
		t.Errorf("workspace ls --all = %q, want [%s %s]", got, ws.Id, other.Id)
	}
	allProj := &pb.ListWorkspacesResponse{}
	c.ok(allProj, "workspace", "ls", "--all-projects")
	if got := workspaceIDs(allProj); !slices.Equal(got, []string{ws.Id, other.Id}) {
		t.Errorf("workspace ls --all-projects = %q, want [%s %s]", got, ws.Id, other.Id)
	}

	shown := &pb.Workspace{}
	c.ok(shown, "workspace", "show", "-s", S)
	if shown.Id != ws.Id || shown.State != pb.WorkspaceState_WORKSPACE_STATE_IDLE || len(shown.Repos) != 1 || shown.Repos[0].FilesChanged != 2 {
		t.Errorf("workspace show = %v", shown)
	}

	// files and file show the checkouts against the base, each path below
	// /work, starting with its repo.
	files := &pb.ListFilesResponse{}
	c.ok(files, "workspace", "files", "-s", S)
	var got []string
	for _, f := range files.Files {
		got = append(got, fmt.Sprintf("%s %s %d %s", f.Path, f.Kind, f.SizeBytes, f.Change))
	}
	slices.Sort(got)
	want := []string{
		"app dir 0 ",
		"app/.gitignore file 8 ",
		"app/src dir 0 ",
		"app/src/keep.txt file 5 ",
		"app/src/lib.txt file 7 modified",
		"app/src/new.txt file 4 added",
	}
	if !slices.Equal(got, want) {
		t.Errorf("workspace files = %q, want %q", got, want)
	}
	file := &pb.FileContent{}
	c.ok(file, "workspace", "file", "-s", S, "app/src/lib.txt")
	if file.Path != "app/src/lib.txt" || file.Text != "edited\n" || !slices.Equal(file.ChangedLines, []int32{1}) {
		t.Errorf("workspace file = %v", file)
	}
	// Repo-relative paths also work inside a checkout / single-repo workspace.
	relFile := &pb.FileContent{}
	c.ok(relFile, "workspace", "file", "-s", S, "src/lib.txt")
	if relFile.Text != "edited\n" {
		t.Errorf("workspace file (repo-relative) = %v", relFile)
	}
	// Passing workspace ID positionally before path produces an actionable -w hint.
	if _, e := c.fails("workspace", "file", "-s", S, ws.Id, "src/lib.txt"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Suggestion, "-w "+ws.Id) {
		t.Errorf("workspace file with positional ws id: %+v", e)
	}
	if _, e := c.fails("workspace", "file", "-s", S, "app/src/missing.txt"); e.Code != api.CodeNotFound {
		t.Errorf("workspace file of a missing file: %+v", e)
	}
	if _, e := c.fails("workspace", "file", "-s", S, "../escape.txt"); e.Code != api.CodeInvalidArgs {
		t.Errorf("workspace file of an escaping path: %+v", e)
	}

	// logs --tail prints a command's last lines.
	cmd := &pb.Command{}
	c.ok(cmd, "run", "-s", S, "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "sh", "-c", "echo one; echo two; echo three")
	c.eventually("the command to end", func() bool { return c.ended(S, cmd.Id) })
	if code, out, errOut := c.hotbed("logs", "-s", S, "--tail", "2", cmd.Id); code != 0 || out != "two\nthree\n" {
		t.Errorf("logs --tail 2: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	// Lines past the response's 1 MiB are left out, and stderr says so. Two
	// lines of 600 KiB fit only the last; binary output arrives as UTF-8.
	big := &pb.Command{}
	c.ok(big, "run", "-s", S, "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "sh", "-c",
		`printf 'first\n'; head -c 614400 /dev/zero | tr '\0' a; echo; head -c 614400 /dev/zero | tr '\0' b; printf '\377\n'`)
	c.eventually("the big command to end", func() bool { return c.ended(S, big.Id) })
	code, out, errOut := c.hotbed("logs", "-s", S, "--tail", "3", big.Id)
	if want := strings.Repeat("b", 614400) + "�\n"; code != 0 || out != want {
		t.Errorf("logs --tail 3 of 1.2 MiB: exit %d, %d bytes of stdout starting %.20q, want the last line alone", code, len(out), out)
	}
	if want := "hotbed: only the last 1 lines fit in one response; hotbed logs " + big.Id + " without -n prints it all\n"; errOut != want {
		t.Errorf("logs --tail 3 of 1.2 MiB: stderr %q, want %q", errOut, want)
	}
	if _, e := c.fails("logs", "-s", S, "--tail", "2", "-f", cmd.Id); e.Code != api.CodeInvalidArgs {
		t.Errorf("logs --tail with -f: %+v", e)
	}
	if _, e := c.fails("logs", "-s", S, "--tail", "-1", cmd.Id); e.Code != api.CodeInvalidArgs {
		t.Errorf("logs --tail -1: %+v", e)
	}

	// release gives the workspace up; the session goes on, and its next run
	// gets another.
	released := releaseResult{}
	c.ok(&released, "workspace", "release", "-s", S)
	if released != (releaseResult{ID: ws.Id, Project: "app", Node: "asahimbp", CockpitURL: c.cockpit().workspace(ws.Id)}) {
		t.Errorf("workspace release = %+v", released)
	}
	after := &pb.ListWorkspacesResponse{}
	c.ok(after, "workspace", "ls", "-s", S)
	if len(after.Workspaces) != 0 {
		t.Errorf("workspace ls after release = %v", after.Workspaces)
	}
	if code, out, errOut := c.hotbed("run", "-s", S, "-r", "app", "--", "cat", "src/lib.txt"); code != 0 || out != "edited\n" {
		t.Fatalf("run after release: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	again := &pb.Workspace{}
	c.ok(again, "workspace", "show", "-s", S)
	if again.Id == ws.Id {
		t.Errorf("run after release went to released workspace %s", ws.Id)
	}
	// Another session's workspace is not this one's to release.
	if _, e := c.fails("workspace", "release", "-s", S, "--node", "nowhere"); e.Code != api.CodeNotFound {
		t.Errorf("release of a workspace the session has not: %+v", e)
	}
}

func workspaceIDs(res *pb.ListWorkspacesResponse) []string {
	var ids []string
	for _, w := range res.Workspaces {
		ids = append(ids, w.Id)
	}
	return ids
}

// Workspaces and commands carry their session's project and can be filtered
// with -p PROJECT.
func TestWorkspaceAndCommandProjectFiltering(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	c.ok(nil, "project", "add", "other", "--repo", origin, "--shared")

	c.ok(nil, "session", "start", "alpha-fox", "-p", "app")
	c.ok(nil, "session", "start", "beta-owl", "-p", "other")

	wsA := c.workspace("alpha-fox", nil)
	wsB := c.workspace("beta-owl", nil)
	if wsA.Project != "app" || wsB.Project != "other" {
		t.Fatalf("workspace projects = %q, %q; want app, other", wsA.Project, wsB.Project)
	}

	wsList := &pb.ListWorkspacesResponse{}
	c.ok(wsList, "workspace", "ls", "-p", "app")
	if got := workspaceIDs(wsList); !slices.Equal(got, []string{wsA.Id}) || wsList.Workspaces[0].Project != "app" {
		t.Errorf("workspace ls -p app = %v", wsList.Workspaces)
	}
	c.ok(wsList, "workspace", "ls", "-p", "other")
	if got := workspaceIDs(wsList); !slices.Equal(got, []string{wsB.Id}) || wsList.Workspaces[0].Project != "other" {
		t.Errorf("workspace ls -p other = %v", wsList.Workspaces)
	}

	cmdA := &pb.Command{}
	cmdB := &pb.Command{}
	c.ok(cmdA, "run", "-s", "alpha-fox", "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "sh", "-c", "sleep 30")
	c.ok(cmdB, "run", "-s", "beta-owl", "-r", "app", "--detach", "-d", "test job", "--mem", "1G", "--", "sh", "-c", "sleep 30")
	t.Cleanup(func() {
		c.hotbed("stop", "-s", "alpha-fox", cmdA.Id)
		c.hotbed("stop", "-s", "beta-owl", cmdB.Id)
	})

	// The sessions' commands; base builds show too (TestPsShowsBaseBuilds).
	cmdIDs := func(res *pb.ListCommandsResponse) []string {
		var out []string
		res.Commands = slices.DeleteFunc(res.Commands, func(c *pb.Command) bool { return c.Kind == "freshen" })
		for _, cmd := range res.Commands {
			out = append(out, cmd.Id)
		}
		return out
	}
	ps := &pb.ListCommandsResponse{}
	c.ok(ps, "ps", "-p", "app")
	if got := cmdIDs(ps); !slices.Equal(got, []string{cmdA.Id}) || ps.Commands[0].Project != "app" {
		t.Errorf("ps -p test = %v", ps.Commands)
	}
	c.ok(ps, "ps", "-p", "other")
	if got := cmdIDs(ps); !slices.Equal(got, []string{cmdB.Id}) || ps.Commands[0].Project != "other" {
		t.Errorf("ps -p other = %v", ps.Commands)
	}
	c.ok(ps, "ps", "--all")
	if got := cmdIDs(ps); len(got) != 2 || !slices.Contains(got, cmdA.Id) || !slices.Contains(got, cmdB.Id) {
		t.Errorf("ps --all = %v, want both commands", got)
	}
}

// download copies files and directories out of a workspace, through the
// controller, byte for byte: a binary file past 1 MiB (past one chunk of
// the stream and one tunnel message), a directory tree with an executable
// and a symlink, and what a command made there.
func TestWorkspaceDownload(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "deft-otter"
	c.ok(nil, "session", "start", S)
	agent := filepath.Join(t.TempDir(), "agent")
	gitIn(t, filepath.Dir(agent), "clone", "--quiet", origin, agent)

	data := make([]byte, 1<<20+333_333)
	r := rand.New(rand.NewPCG(7, 11))
	for i := range data {
		data[i] = byte(r.UintN(256))
	}
	if err := os.MkdirAll(filepath.Join(agent, "out/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "out/data.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "out/tool.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agent, "out/sub/notes.txt"), "notes\n")
	if err := os.Symlink("sub/notes.txt", filepath.Join(agent, "out/link")); err != nil {
		t.Fatal(err)
	}
	c.chdir(agent)
	// A command makes a file of its own, 2 MiB of a pattern, beside them.
	if code, out, errOut := c.hotbed("run", "-s", S, "-r", "app", "-d", "generate test file", "--mem", "1G", "--", "sh", "-c",
		`awk 'BEGIN { for (i = 0; i < 131072; i++) printf "%015d\n", i }' > made.txt`); code != 0 {
		t.Fatalf("run: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	ws := &pb.Workspace{}
	c.ok(ws, "workspace", "show", "-s", S)

	dst := t.TempDir()
	got := downloadResult{}
	c.ok(&got, "workspace", "download", "-s", S, "-o", dst, "app/out", "app/made.txt")
	if want := (downloadResult{Workspace: ws.Id, Dir: dst, Files: 4, Dirs: 2, Symlinks: 1, Bytes: int64(len(data)) + 18 + 6 + 131072*16}); !reflect.DeepEqual(got, want) {
		t.Errorf("workspace download = %+v, want %+v", got, want)
	}
	var made strings.Builder
	for i := range 131072 {
		fmt.Fprintf(&made, "%015d\n", i)
	}
	for _, f := range []struct {
		rel  string
		data []byte
		mode os.FileMode
	}{
		{"out/data.bin", data, 0o644},
		{"out/tool.sh", []byte("#!/bin/sh\necho hi\n"), 0o755},
		{"out/sub/notes.txt", []byte("notes\n"), 0o644},
		{"made.txt", []byte(made.String()), 0o644},
	} {
		p := filepath.Join(dst, f.rel)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Error(err)
			continue
		}
		if !bytes.Equal(b, f.data) {
			t.Errorf("%s: %d bytes that differ from the %d in the workspace", f.rel, len(b), len(f.data))
		}
		if fi, err := os.Lstat(p); err != nil || fi.Mode() != f.mode {
			t.Errorf("%s: mode %v, %v; want %v", f.rel, fi.Mode(), err, f.mode)
		}
	}
	if target, err := os.Readlink(filepath.Join(dst, "out/link")); err != nil || target != "sub/notes.txt" {
		t.Errorf("out/link -> %q, %v; want -> sub/notes.txt", target, err)
	}
	// Its plain text reads the size as a person does (a large count once
	// printed as 3.479085e+06).
	again := t.TempDir()
	if code, out, errOut := c.hotbed("workspace", "download", "-s", S, "-o", again, "app/out", "app/made.txt"); code != 0 || out != "4 files (3.3 MiB), 2 directories, 1 symlinks into "+again+"\n" {
		t.Errorf("workspace download: exit %d, stdout %q, stderr %q", code, out, errOut)
	}

	// The same by the workspace's ID, by an absolute path, into a directory
	// made for it, relative to where it is run.
	c.ok(nil, "workspace", "download", "-w", ws.Id, "-o", "fetched", "/work/app/out/sub")
	if b, err := os.ReadFile(filepath.Join(agent, "fetched/sub/notes.txt")); err != nil || string(b) != "notes\n" {
		t.Errorf("download -w into fetched: %q, %v", b, err)
	}

	// Single-file download into an existing file path (`-o <file>`) overwrites it
	// in place instead of failing with mkdir file-exists, and repo-relative paths
	// (omitting `<repo>/`) resolve automatically inside a checkout.
	existingDest := filepath.Join(t.TempDir(), "notes.txt")
	write(t, existingDest, "stale\n")
	c.ok(nil, "workspace", "download", "-s", S, "out/sub/notes.txt", "-o", existingDest)
	if b, err := os.ReadFile(existingDest); err != nil || string(b) != "notes\n" {
		t.Errorf("download -o existing file: %q, %v", b, err)
	}
	newFileDest := filepath.Join(t.TempDir(), "renamed.txt")
	c.ok(nil, "workspace", "download", "-s", S, "out/sub/notes.txt", "-o", newFileDest)
	if b, err := os.ReadFile(newFileDest); err != nil || string(b) != "notes\n" {
		t.Errorf("download -o new file: %q, %v", b, err)
	}

	if _, e := c.fails("workspace", "download", "-s", S, "-o", dst, "app/missing"); e.Code != api.CodeNotFound || e.Message != "/work/app/missing: no such file or directory in the workspace" {
		t.Errorf("download of a missing path: %+v", e)
	}
	if _, e := c.fails("workspace", "download", "-s", S, "-o", dst, "app/out/sub/notes.txt", "/tmp/notes.txt"); e.Code != api.CodeInvalidArgs {
		t.Errorf("download of two paths of one name: %+v", e)
	}
	// Passing a local destination path as a second positional argument without -o
	// hints to use -o DIR (both when basenames collide and when the local path is
	// not found in the workspace).
	localDir := t.TempDir()
	localSameName := filepath.Join(localDir, "notes.txt")
	if _, e := c.fails("workspace", "download", "-s", S, "app/out/sub/notes.txt", localSameName); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Suggestion, "-o DIR") {
		t.Errorf("download with local same-name dest = %+v, want INVALID_ARGS with -o DIR suggestion", e)
	}
	localOtherName := filepath.Join(localDir, "saved.txt")
	if _, e := c.fails("workspace", "download", "-s", S, "app/out/sub/notes.txt", localOtherName); e.Code != api.CodeNotFound || !strings.Contains(e.Suggestion, "-o DIR") {
		t.Errorf("download with local dest = %+v, want NOT_FOUND with -o DIR suggestion", e)
	}
	// Passing a workspace ID as a positional argument instead of -w hints -w.
	if _, e := c.fails("workspace", "download", "-s", S, ws.Id, "app/out/sub/notes.txt"); e.Code != api.CodeNotFound || !strings.Contains(e.Suggestion, "-w "+ws.Id) {
		t.Errorf("download with positional workspace id = %+v, want NOT_FOUND with -w suggestion", e)
	}
}

func TestWorkspacePutRmAndSnapshotsCLI(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	origin := upstream(t)
	c.addRepo(origin)
	const S = "swift-fox"
	c.ok(nil, "session", "start", S)
	ws := c.workspace(S, nil)

	// 1. workspace put (--text, --mkdir, --mode) + workspace rm.
	putRes := &pb.PutFileResponse{}
	c.ok(putRes, "workspace", "put", "-s", S, "--mkdir", "--mode", "0600", "--text", "hello-put", "app/injected/cfg.txt")
	if putRes.Path != "/work/app/injected/cfg.txt" || putRes.SizeBytes != 9 {
		t.Fatalf("workspace put = %+v", putRes)
	}
	// Append works.
	appRes := &pb.PutFileResponse{}
	c.ok(appRes, "workspace", "put", "-w", ws.Id, "--append", "--text=-more", "/work/app/injected/cfg.txt")
	if appRes.SizeBytes != 14 {
		t.Fatalf("workspace put append = %+v", appRes)
	}
	// Cross both the CLI and controller chunk boundaries with a short tail.
	bigLocal := filepath.Join(t.TempDir(), "big.bin")
	bigData := bytes.Repeat([]byte{0x42, 0x99, 0x00, 0xfe}, 1_100_001)
	if err := os.WriteFile(bigLocal, bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	bigRes := &pb.PutFileResponse{}
	c.ok(bigRes, "workspace", "put", "-w", ws.Id, "--file", bigLocal, "app/injected/big.bin")
	if bigRes.SizeBytes != int64(len(bigData)) {
		t.Fatalf("large workspace put = %+v, want %d bytes", bigRes, len(bigData))
	}
	// Verify downloaded content matches byte for byte.
	dlDir := t.TempDir()
	c.ok(nil, "workspace", "download", "-w", ws.Id, "-o", dlDir, "app/injected/cfg.txt", "app/injected/big.bin")
	if b, err := os.ReadFile(filepath.Join(dlDir, "cfg.txt")); err != nil || string(b) != "hello-put-more" {
		t.Fatalf("cfg.txt = %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dlDir, "big.bin")); err != nil || !bytes.Equal(b, bigData) {
		t.Fatalf("big.bin mismatch: len=%d err=%v", len(b), err)
	}

	// Delete file and recursive directory.
	rmRes := &pb.DeleteFileResponse{}
	c.ok(rmRes, "workspace", "rm", "-w", ws.Id, "app/injected/cfg.txt")
	if !rmRes.Deleted {
		t.Fatalf("workspace rm = %+v, want deleted=true", rmRes)
	}
	rmForce := &pb.DeleteFileResponse{}
	c.ok(rmForce, "workspace", "rm", "-w", ws.Id, "-f", "app/injected/cfg.txt")
	if rmForce.Deleted {
		t.Fatalf("workspace rm -f missing = %+v, want deleted=false", rmForce)
	}
	c.ok(rmRes, "workspace", "rm", "-w", ws.Id, "-r", "app/injected")
	if !rmRes.Deleted {
		t.Fatalf("workspace rm -r = %+v, want deleted=true", rmRes)
	}

	// 2. Snapshot RPCs (exercising every WorkspaceService snapshot RPC through CLI + controller).
	snaps := &pb.ListWorkspaceSnapshotsResponse{}
	c.ok(snaps, "workspace", "snapshots", "--all")
	if len(snaps.Snapshots) != 0 {
		t.Fatalf("expected 0 snapshots initially, got %+v", snaps.Snapshots)
	}
	if _, e := c.fails("workspace", "snapshot", "-w", ws.Id, "--name", "test"); e.Code != api.CodePlatformNotSupported {
		t.Fatalf("snapshot on non-cladefs worker = %+v, want PlatformNotSupported", e)
	}
	if _, e := c.fails("workspace", "capture", "-w", ws.Id); e.Code != api.CodePlatformNotSupported {
		t.Fatalf("capture on non-cladefs worker = %+v, want PlatformNotSupported", e)
	}
	if _, e := c.fails("workspace", "snapshot-show", "snap-missing"); e.Code != api.CodeNotFound {
		t.Fatalf("snapshot-show missing = %+v, want NotFound", e)
	}
	if _, e := c.fails("workspace", "snapshot-rm", "snap-missing"); e.Code != api.CodeNotFound {
		t.Fatalf("snapshot-rm missing = %+v, want NotFound", e)
	}

	// 3. Resumable capture RPCs & CLI validation (exercises ListWorkspaceCaptures & DeleteWorkspaceCapture).
	caps := &pb.ListWorkspaceCapturesResponse{}
	c.ok(caps, "workspace", "captures", "--all")
	if len(caps.Captures) != 0 {
		t.Fatalf("expected 0 captures initially, got %+v", caps.Captures)
	}
	if _, e := c.fails("workspace", "capture-rm", "cap-missing"); e.Code != api.CodeNotFound {
		t.Fatalf("capture-rm missing = %+v, want NotFound", e)
	}
	if _, e := c.fails("run", "-s", S, "--resume-capture", "cap-missing", "--no-capture", "--", "true"); e.Code != api.CodeInvalidArgs {
		t.Fatalf("run --resume-capture --no-capture = %+v, want InvalidArgs", e)
	}
	if _, e := c.fails("run", "-s", S, "--resume-capture", "cap-missing", "--fresh", "--", "true"); e.Code != api.CodeInvalidArgs {
		t.Fatalf("run --resume-capture --fresh = %+v, want InvalidArgs", e)
	}
	if _, e := c.fails("run", "-s", S, "-r", "app", "--fresh", "--no-sync", "--", "true"); e.Code != api.CodeInvalidArgs || !strings.Contains(e.Suggestion, "hotbed project rebuild") {
		t.Fatalf("run -r app --fresh --no-sync = %+v, want InvalidArgs suggesting hotbed project rebuild", e)
	}
	if _, e := c.fails("run", "-s", S, "--resume-capture", "cap-missing", "--", "true"); e.Code != api.CodeNotFound {
		t.Fatalf("run --resume-capture missing = %+v, want NotFound", e)
	}
}

func TestCaptureResumeCommandFormattingAndHint(t *testing.T) {
	t.Parallel()
	cmd := &runCmd{
		repoFlag:     repoFlag{Repo: "browsish"},
		NoSync:       true,
		Wait:         "0",
		commandFlags: commandFlags{Kind: "build", VMCPUs: 16, VMMem: "32G", Env: []string{"FOO=bar baz"}},
	}
	got := formatCaptureResumeCmd(cmd, "cap-1234abcd", []string{"bash", "-c", "ninja -C out/Release chrome"})
	want := "hotbed run --resume-capture cap-1234abcd -r browsish --no-sync --wait 0 --kind build --vm-cpus 16 --vm-mem 32G --env 'FOO=bar baz' -- bash -c 'ninja -C out/Release chrome'"
	if got != want {
		t.Fatalf("formatCaptureResumeCmd =\n  %s\nwant:\n  %s", got, want)
	}

	// Attached runs with a description (required for commands >20 chars) must
	// preserve -d in the resume command too.
	cmd.Description = "build release chrome"
	gotWithDesc := formatCaptureResumeCmd(cmd, "cap-1234abcd", []string{"bash", "-c", "ninja -C out/Release chrome"})
	wantWithDesc := "hotbed run --resume-capture cap-1234abcd -r browsish --no-sync --wait 0 -d 'build release chrome' --kind build --vm-cpus 16 --vm-mem 32G --env 'FOO=bar baz' -- bash -c 'ninja -C out/Release chrome'"
	if gotWithDesc != wantWithDesc {
		t.Fatalf("formatCaptureResumeCmd(with desc) =\n  %s\nwant:\n  %s", gotWithDesc, wantWithDesc)
	}
	cmd.Description = ""

	var stderr bytes.Buffer
	ws := &pb.Workspace{
		Id:          "ws1",
		CaptureBase: true,
		CaptureId:   "cap-1234abcd",
		CladefsCell: &pb.CladefsCell{Tenant: 1, Cell: 9042},
	}
	cmd.maybePrintCaptureResume(&stderr, ws, []string{"make", "-j"})
	out := stderr.String()
	if !strings.Contains(out, "capture cap-1234abcd preserved in R2 (cell 1/9042)") ||
		!strings.Contains(out, "hotbed run --resume-capture cap-1234abcd") ||
		!strings.Contains(out, "-- make -j") {
		t.Fatalf("maybePrintCaptureResume stderr = %q", out)
	}
}

// Regression test for #19597: long-running workspace unary RPCs
// (CaptureWorkspaceBase, SnapshotWorkspace, MigrateWorkspace, and
// VM-booting file RPCs) must use d.stream (no short ResponseHeaderTimeout)
// rather than d.http, otherwise slow R2 uploads or VM boots fail with
// "http2: timeout awaiting response headers" even while the worker succeeds.
func TestLongWorkspaceRPCsUseStreamClientNotShortHTTPTimeout(t *testing.T) {
	t.Parallel()

	const (
		headerTimeout = 250 * time.Millisecond
		handlerDelay  = 450 * time.Millisecond
	)

	writeProto := func(w http.ResponseWriter, r *http.Request, msg proto.Message) {
		if strings.Contains(r.Header.Get("Content-Type"), "application/proto") {
			b, err := proto.Marshal(msg)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/proto")
			_, _ = w.Write(b)
			return
		}
		b, err := protojson.Marshal(msg)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}

	ws := &pb.Workspace{
		Id:      "ws-big",
		NodeId:  "node-1",
		Node:    "vultr-ord-b92f",
		Project: "browsish",
		Runtime: "vm",
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hotbed.v1.WorkspaceService/GetWorkspace":
			writeProto(w, r, ws)
			return
		case "/hotbed.v1.ClusterService/ListNodes":
			writeProto(w, r, &pb.ListNodesResponse{
				Nodes: []*pb.Node{{Id: "node-1", Hostname: "vultr-ord-b92f", Online: true}},
			})
			return
		}

		// Simulate an R2 sync / VM boot longer than d.http's ResponseHeaderTimeout.
		select {
		case <-time.After(handlerDelay):
		case <-r.Context().Done():
			return
		}

		switch r.URL.Path {
		case "/hotbed.v1.WorkspaceService/CaptureWorkspaceBase":
			writeProto(w, r, &pb.SharedBase{
				Cell: &pb.CladefsCell{Tenant: 0, Cell: 42, Version: 7, BaseId: "browsish-vm-cap-ws-big", Project: "browsish"},
			})
		case "/hotbed.v1.WorkspaceService/SnapshotWorkspace":
			writeProto(w, r, &pb.WorkspaceSnapshot{
				Id: "snap-1", WorkspaceId: ws.Id, Project: ws.Project,
				Cell: &pb.CladefsCell{Tenant: 0, Cell: 43, Version: 1},
			})
		case "/hotbed.v1.WorkspaceService/MigrateWorkspace":
			writeProto(w, r, &pb.MigratedWorkspace{WorkspaceId: ws.Id, SourceNode: "vultr-ord-b92f", TargetNode: "ubu1"})
		case "/hotbed.v1.WorkspaceService/ListFiles":
			writeProto(w, r, &pb.ListFilesResponse{})
		case "/hotbed.v1.WorkspaceService/GetFile":
			writeProto(w, r, &pb.FileContent{Path: "foo.txt", Text: "hello\n"})
		case "/hotbed.v1.WorkspaceService/PutFile":
			writeProto(w, r, &pb.PutFileResponse{Path: "foo.txt", SizeBytes: 2})
		case "/hotbed.v1.WorkspaceService/DeleteFile":
			writeProto(w, r, &pb.DeleteFileResponse{Path: "foo.txt"})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "unimplemented", "message": r.URL.Path})
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	baseTr := srv.Client().Transport.(*http.Transport)
	shortTr := baseTr.Clone()
	shortTr.ResponseHeaderTimeout = headerTimeout
	streamTr := baseTr.Clone()
	streamTr.ResponseHeaderTimeout = 0

	// Sanity check: the short ResponseHeaderTimeout on d.http actually triggers
	// the HTTP/2 response-header timeout against our delayed endpoint.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/hotbed.v1.WorkspaceService/CaptureWorkspaceBase", bytes.NewReader([]byte("{}")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if resp, err := (&http.Client{Transport: shortTr}).Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("expected short ResponseHeaderTimeout client to time out on slow CaptureWorkspaceBase")
	} else if !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Fatalf("short client err = %v, want timeout awaiting response headers", err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"capture", []string{"workspace", "capture", "-w", ws.Id}},
		{"snapshot", []string{"workspace", "snapshot", "-w", ws.Id}},
		{"migrate", []string{"workspace", "migrate", ws.Id}},
		{"files", []string{"workspace", "files", "-w", ws.Id}},
		{"file", []string{"workspace", "file", "-w", ws.Id, "foo.txt"}},
		{"put", []string{"workspace", "put", "-w", ws.Id, "foo.txt", "--text", "hi"}},
		{"rm", []string{"workspace", "rm", "-w", ws.Id, "foo.txt"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			d := deps{
				here:       newTestHere(t, nil).here(),
				http:       &http.Client{Transport: shortTr},
				stream:     &http.Client{Transport: streamTr},
				stdout:     &stdout,
				stderr:     &stderr,
				stdin:      strings.NewReader(""),
				controller: func() (string, error) { return srv.URL, nil },
			}
			args := append([]string{"--json"}, tc.args...)
			if code := run(t.Context(), args, d); code != 0 {
				t.Fatalf("hotbed %v exited %d (stdout=%q stderr=%q)", tc.args, code, stdout.String(), stderr.String())
			}
		})
	}
}
