package t3bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ThreadState summarizes a local T3 Code thread's existence and busy state.
type ThreadState struct {
	Exists bool
	// Link is the thread's URL as T3 Code gives it
	// (https://app.t3.codes/threads/ENVIRONMENT/THREAD), which opens the
	// thread in the T3 Code app or on the web.
	Link                   string
	Status                 string
	ActiveRunID            string
	PendingRequestCount    int
	BlockedOnThreadWait    bool
	Archived               bool
	Settled                bool
	PendingBackgroundTasks int
	PullRequests           []PullRequest
}

// IsBusy reports whether the thread is currently executing or waiting on human
// input and should not be sent a wake message yet.
func (s ThreadState) IsBusy() bool {
	if s.PendingRequestCount > 0 || strings.TrimSpace(s.ActiveRunID) != "" || s.BlockedOnThreadWait || s.PendingBackgroundTasks > 0 {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(s.Status)) {
	case "running", "preparing", "starting", "queued", "waiting":
		return true
	default:
		return false
	}
}

// IsRunning reports whether the thread exists on this machine, is neither
// archived nor settled, and is actively executing or waiting on ongoing work.
func (s ThreadState) IsRunning() bool {
	return s.Exists && !s.Archived && !s.Settled && s.IsBusy()
}

// T3Client talks to the local T3 Code server.
type T3Client interface {
	ThreadStatus(ctx context.Context, threadID string) (ThreadState, error)
	SendMessage(ctx context.Context, threadID string, message string) error
	// StartThread starts a thread and returns its ID. It fails with
	// ErrT3NotRunning when no server was there to start one.
	StartThread(ctx context.Context, t NewThread) (string, error)
}

// ErrT3NotRunning says that no local T3 Code server took the call.
var ErrT3NotRunning = errors.New("T3 Code is not running")

// NewThread is a thread to start, in a new git worktree of a T3 Code project.
type NewThread struct {
	// ProjectDir is a folder inside the project.
	ProjectDir string
	// Base is the branch, tag or commit its worktree starts from.
	Base    string
	Title   string
	Message string
	// Provider and Model are given together, or neither for the project's
	// default; Options are the model's, as id=value.
	Provider, Model string
	Options         []string
}

// CLIClient invokes the local `t3` CLI binary.
type CLIClient struct {
	Binary  string
	BaseDir string
}

// ResolveT3Binary locates the local Dockyard 7 (`d7`) or T3 Code (`t3`) CLI
// binary, checking explicit, $T3_BIN, $T3CODE_CLI_PATH, Dockyard 7's bundled
// ~/.d7/bin/d7, `d7` on PATH, legacy ~/.t3/bin/t3, and `t3` on PATH (important
// for LaunchAgents where PATH omits ~/.d7/bin and ~/.t3/bin).
func ResolveT3Binary(explicit string) (string, error) {
	if bin := strings.TrimSpace(explicit); bin != "" {
		if _, err := os.Stat(bin); err == nil {
			return bin, nil
		}
		if p, err := exec.LookPath(bin); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("t3 binary %q not found", bin)
	}
	for _, envName := range []string{"T3_BIN", "T3CODE_CLI_PATH"} {
		if envBin := strings.TrimSpace(os.Getenv(envName)); envBin != "" {
			if _, err := os.Stat(envBin); err == nil {
				return envBin, nil
			}
			if p, err := exec.LookPath(envBin); err == nil {
				return p, nil
			}
			if envName == "T3_BIN" {
				return "", fmt.Errorf("T3_BIN %q not found", envBin)
			}
		}
	}
	home, homeErr := os.UserHomeDir()
	if homeErr == nil {
		if cand := filepath.Join(home, ".d7", "bin", "d7"); fileExists(cand) {
			return cand, nil
		}
	}
	if p, err := exec.LookPath("d7"); err == nil {
		return p, nil
	}
	if homeErr == nil {
		if cand := filepath.Join(home, ".t3", "bin", "t3"); fileExists(cand) {
			return cand, nil
		}
	}
	if p, err := exec.LookPath("t3"); err == nil {
		return p, nil
	}
	if homeErr == nil {
		for _, cand := range []string{
			filepath.Join(home, ".local", "bin", "d7"),
			filepath.Join(home, ".local", "bin", "t3"),
			"/opt/homebrew/bin/d7",
			"/opt/homebrew/bin/t3",
			"/usr/local/bin/d7",
			"/usr/local/bin/t3",
		} {
			if fileExists(cand) {
				return cand, nil
			}
		}
	}
	return "", errors.New("could not find `d7` or `t3` CLI on PATH or in ~/.d7/bin/d7 or ~/.t3/bin/t3 (pass --t3-bin or set T3_BIN)")
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// PullRequest is a PR explicitly associated with a T3 thread.
type PullRequest struct {
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Number     int32  `json:"number"`
	State      string `json:"state"`
	URL        string `json:"url"`
}

type t3ThreadShowOutput struct {
	Thread *struct {
		PullRequests           []PullRequest     `json:"pullRequests"`
		LinkedPullRequest      *PullRequest      `json:"linkedPullRequest"`
		ThreadID               string            `json:"threadId"`
		Link                   string            `json:"link"`
		Status                 string            `json:"status"`
		ActiveRunID            *string           `json:"activeRunId"`
		PendingRequestCount    int               `json:"pendingRequestCount"`
		BlockedOnThreadWait    bool              `json:"blockedOnThreadWait"`
		Archived               bool              `json:"archived"`
		Settled                bool              `json:"settled"`
		PendingBackgroundTasks []json.RawMessage `json:"pendingBackgroundTasks"`
	} `json:"thread"`
	Error *string `json:"error"`
}

// ThreadStatus queries `t3 thread show <threadID> --messages 0 --json`.
// When the local T3 Code server is reachable but does not have threadID,
// ThreadStatus returns (ThreadState{Exists: false}, nil) so multi-machine setups
// skip threads hosted elsewhere.
func (c *CLIClient) ThreadStatus(ctx context.Context, threadID string) (ThreadState, error) {
	if strings.TrimSpace(c.Binary) == "" {
		return ThreadState{}, errors.New("t3 CLI binary path is empty")
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	args := []string{"thread", "show"}
	if dir := strings.TrimSpace(c.BaseDir); dir != "" {
		args = append(args, "--base-dir", dir)
	}
	args = append(args, threadID, "--messages", "0", "--json")

	cmd := exec.CommandContext(callCtx, c.Binary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		if isThreadNotFoundOutput(combined) {
			return ThreadState{Exists: false}, nil
		}
		if combined != "" {
			return ThreadState{}, fmt.Errorf("t3 thread show %s: %w: %s", threadID, err, combined)
		}
		return ThreadState{}, fmt.Errorf("t3 thread show %s: %w", threadID, err)
	}

	var parsed t3ThreadShowOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return ThreadState{}, fmt.Errorf("parse t3 thread show %s JSON: %w (stdout: %s)", threadID, err, strings.TrimSpace(stdout.String()))
	}
	if parsed.Thread == nil {
		if parsed.Error != nil && isThreadNotFoundOutput(*parsed.Error) {
			return ThreadState{Exists: false}, nil
		}
		return ThreadState{}, fmt.Errorf("t3 thread show %s returned no thread object", threadID)
	}
	prs := parsed.Thread.PullRequests
	if link := parsed.Thread.LinkedPullRequest; link != nil {
		prs = append(prs, *link)
	}
	activeRun := ""
	if parsed.Thread.ActiveRunID != nil {
		activeRun = *parsed.Thread.ActiveRunID
	}
	return ThreadState{
		Exists:                 true,
		PullRequests:           prs,
		Link:                   parsed.Thread.Link,
		Status:                 parsed.Thread.Status,
		ActiveRunID:            activeRun,
		PendingRequestCount:    parsed.Thread.PendingRequestCount,
		BlockedOnThreadWait:    parsed.Thread.BlockedOnThreadWait,
		Archived:               parsed.Thread.Archived,
		Settled:                parsed.Thread.Settled,
		PendingBackgroundTasks: len(parsed.Thread.PendingBackgroundTasks),
	}, nil
}

// SendMessage delivers message to threadID via `t3 thread send <threadID> - --json`
// with the message piped on stdin.
func (c *CLIClient) SendMessage(ctx context.Context, threadID string, message string) error {
	if strings.TrimSpace(c.Binary) == "" {
		return errors.New("t3 CLI binary path is empty")
	}
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	args := []string{"thread", "send"}
	if dir := strings.TrimSpace(c.BaseDir); dir != "" {
		args = append(args, "--base-dir", dir)
	}
	args = append(args, threadID, "-", "--json")

	cmd := exec.CommandContext(callCtx, c.Binary, args...)
	cmd.Stdin = strings.NewReader(message)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		if combined != "" {
			return fmt.Errorf("t3 thread send %s: %w: %s", threadID, err, combined)
		}
		return fmt.Errorf("t3 thread send %s: %w", threadID, err)
	}
	return nil
}

// StartThread runs `t3 thread start PROJECT - --worktree BASE --json` with the
// message piped on stdin.
func (c *CLIClient) StartThread(ctx context.Context, t NewThread) (string, error) {
	if strings.TrimSpace(c.Binary) == "" {
		return "", errors.New("t3 CLI binary path is empty")
	}
	args := []string{"thread", "start"}
	if dir := strings.TrimSpace(c.BaseDir); dir != "" {
		args = append(args, "--base-dir", dir)
	}
	args = append(args, "--title", t.Title, "--worktree", t.Base)
	if t.Model != "" {
		args = append(args, "--provider", t.Provider, "--model", t.Model)
	}
	for _, o := range t.Options {
		args = append(args, "--option", o)
	}
	args = append(args, t.ProjectDir, "-", "--json")

	cmd := exec.CommandContext(ctx, c.Binary, args...)
	cmd.Stdin = strings.NewReader(t.Message)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
		if isServerDownOutput(combined) {
			return "", fmt.Errorf("%w: %s", ErrT3NotRunning, combined)
		}
		return "", fmt.Errorf("t3 thread start in %s: %w: %s", t.ProjectDir, err, combined)
	}
	var started struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &started); err != nil || started.ThreadID == "" {
		return "", fmt.Errorf("t3 thread start in %s named no thread: %s", t.ProjectDir, strings.TrimSpace(stdout.String()))
	}
	return started.ThreadID, nil
}

// CheckProject fails unless dir is inside a project of the local T3 Code.
func (c *CLIClient) CheckProject(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"thread", "list", "--project", dir, "--json"}
	if base := strings.TrimSpace(c.BaseDir); base != "" {
		args = append(args, "--base-dir", base)
	}
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("t3 thread list --project %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func isServerDownOutput(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "no running t3 code server") ||
		strings.Contains(lower, "could not reach the t3 code server") ||
		strings.Contains(lower, "no running dockyard 7 server") ||
		strings.Contains(lower, "could not reach the dockyard 7 server") ||
		strings.Contains(lower, "no running d7 server") ||
		strings.Contains(lower, "could not reach the d7 server") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "econnrefused")
}

func isThreadNotFoundOutput(out string) bool {
	if isServerDownOutput(out) {
		return false
	}
	lower := strings.ToLower(out)
	return strings.Contains(lower, "is no longer available") ||
		strings.Contains(lower, "thread not found") ||
		strings.Contains(lower, "no such thread")
}
