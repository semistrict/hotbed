package api

import (
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	hotbedv1 "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

func TestCommandInterventionHelpers(t *testing.T) {
	pauseIV := &hotbedv1.CommandIntervention{
		Seq:       1,
		Kind:      hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE,
		By:        &hotbedv1.Stamp{At: 1000, Host: "laptop"},
		Comment:   "investigating lock contention",
		Diagnosed: true,
	}
	resumeIV := &hotbedv1.CommandIntervention{
		Seq:  2,
		Kind: hotbedv1.InterventionKind_INTERVENTION_KIND_RESUME,
		By:   &hotbedv1.Stamp{At: 2000, Session: "brave-otter", Host: "macbook"},
	}
	stopIV := &hotbedv1.CommandIntervention{
		Seq:              3,
		Kind:             hotbedv1.InterventionKind_INTERVENTION_KIND_STOP,
		By:               &hotbedv1.Stamp{At: 3000, Host: "laptop"},
		Comment:          "stuck on network",
		DiagnosticsError: "process inspection is not configured",
	}

	pausedCmd := &hotbedv1.Command{
		Id:            "cmd-1",
		SessionId:     "sess-a",
		State:         hotbedv1.CommandState_COMMAND_STATE_PAUSED,
		Interventions: []*hotbedv1.CommandIntervention{pauseIV},
	}
	if !PausedByHand(pausedCmd) {
		t.Fatal("PausedByHand(pausedCmd) = false, want true")
	}
	if StoppedByHand(pausedCmd) {
		t.Fatal("StoppedByHand(pausedCmd) = true, want false")
	}
	if got := ByHand(pausedCmd); got != pauseIV {
		t.Fatalf("ByHand(pausedCmd) = %v, want %v", got, pauseIV)
	}
	if got := LastIntervention(pausedCmd, hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE); got != pauseIV {
		t.Fatalf("LastIntervention(PAUSE) = %v, want %v", got, pauseIV)
	}

	note := InterventionNote(pausedCmd, pauseIV)
	for _, want := range []string{
		`paused by laptop: "investigating lock contention".`,
		"hotbed diagnostics cmd-1.",
		"hotbed resume -s sess-a cmd-1",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("InterventionNote = %q, missing %q", note, want)
		}
	}

	// Resumed then paused by soft limit is NOT paused by hand.
	softPausedCmd := &hotbedv1.Command{
		Id:            "cmd-1",
		State:         hotbedv1.CommandState_COMMAND_STATE_PAUSED,
		Interventions: []*hotbedv1.CommandIntervention{pauseIV, resumeIV},
	}
	if PausedByHand(softPausedCmd) {
		t.Fatal("PausedByHand(softPausedCmd) = true, want false")
	}
	if ByHand(softPausedCmd) != nil {
		t.Fatalf("ByHand(softPausedCmd) = %v, want nil", ByHand(softPausedCmd))
	}
	if got := LastIntervention(softPausedCmd, hotbedv1.InterventionKind_INTERVENTION_KIND_UNSPECIFIED); got != resumeIV {
		t.Fatalf("LastIntervention(UNSPECIFIED) = %v, want resumeIV", got)
	}

	stoppedCmd := &hotbedv1.Command{
		Id:            "cmd-1",
		State:         hotbedv1.CommandState_COMMAND_STATE_CANCELLED,
		Interventions: []*hotbedv1.CommandIntervention{pauseIV, resumeIV, stopIV},
	}
	if !StoppedByHand(stoppedCmd) {
		t.Fatal("StoppedByHand(stoppedCmd) = false, want true")
	}
	if PausedByHand(stoppedCmd) {
		t.Fatal("PausedByHand(stoppedCmd) = true, want false")
	}
	stopNote := InterventionNote(stoppedCmd, stopIV)
	for _, want := range []string{
		`stopped by laptop: "stuck on network".`,
		"No diagnostics: process inspection is not configured.",
	} {
		if !strings.Contains(stopNote, want) {
			t.Errorf("stop InterventionNote = %q, missing %q", stopNote, want)
		}
	}

	if got := Who(resumeIV.By); got != "session brave-otter on macbook" {
		t.Errorf("Who(session+host) = %q", got)
	}
	if got := Who(&hotbedv1.Stamp{Session: "brave-otter"}); got != "session brave-otter" {
		t.Errorf("Who(session) = %q", got)
	}
	if got := Who(&hotbedv1.Stamp{Host: "ubu1", ActorKind: hotbedv1.ActorKind_ACTOR_KIND_NODE}); got != "the node ubu1" {
		t.Errorf("Who(node) = %q", got)
	}
	if got := Who(nil); got != "someone" {
		t.Errorf("Who(nil) = %q", got)
	}

	// CodeCommandStopped maps to Connect CodeAborted and round-trips through ToConnect/FromConnect.
	err := ToConnect(Errorf(CodeCommandStopped, "stopped"))
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Errorf("connect.CodeOf(CodeCommandStopped) = %v, want Aborted", connect.CodeOf(err))
	}
	if CodeOf(err) != CodeCommandStopped {
		t.Errorf("CodeOf = %q, want %q", CodeOf(err), CodeCommandStopped)
	}
}

func TestFormatStartErrorReasonAndStartError(t *testing.T) {
	t.Parallel()

	// FormatStartErrorReason strips Connect wire code prefixes and redundant
	// "start command: " wrappers from guestd/native-host errors.
	guestErr := connect.NewError(connect.CodeFailedPrecondition, `start command: exec: "pnpm": executable file not found in $PATH`)
	gotReason := FormatStartErrorReason(guestErr)
	wantReason := `could not start: exec: "pnpm": executable file not found in $PATH`
	if gotReason != wantReason {
		t.Fatalf("FormatStartErrorReason = %q, want %q", gotReason, wantReason)
	}

	for _, tc := range []struct {
		name           string
		reason         string
		wantCode       Code
		wantMsgSubstr  string
		wantSuggSubstr string
	}{
		{
			name:           "missing_bin_new_worker",
			reason:         wantReason,
			wantCode:       CodeNotFound,
			wantMsgSubstr:  `executable "pnpm" not found in workspace $PATH`,
			wantSuggSubstr: ".hotbed/steps",
		},
		{
			name:           "missing_bin_legacy_worker",
			reason:         `could not start: failed_precondition: start command: exec: "pnpm": executable file not found in $PATH`,
			wantCode:       CodeNotFound,
			wantMsgSubstr:  `executable "pnpm" not found in workspace $PATH`,
			wantSuggSubstr: "hotbed-setup-steps",
		},
		{
			name:           "shell_syntax_argv0",
			reason:         `could not start: failed_precondition: start command: exec: "pnpm test && echo ok": executable file not found in $PATH; argv[0] is executed directly without a shell — pass e.g. sh -c '...' to run shell syntax`,
			wantCode:       CodeInvalidArgs,
			wantMsgSubstr:  "argv[0] is executed directly without a shell",
			wantSuggSubstr: "-c",
		},
		{
			name:           "missing_workdir",
			reason:         `could not start: working directory /work/missing does not exist`,
			wantCode:       CodeNotFound,
			wantMsgSubstr:  "working directory /work/missing does not exist",
			wantSuggSubstr: "workspace",
		},
		{
			name:           "missing_explicit_path",
			reason:         `could not start: fork/exec ./scripts/run.sh: no such file or directory`,
			wantCode:       CodeNotFound,
			wantMsgSubstr:  "no such file or directory",
			wantSuggSubstr: ".hotbed/steps",
		},
		{
			name:           "permission_denied",
			reason:         `could not start: fork/exec ./scripts/run.sh: permission denied`,
			wantCode:       CodeInvalidArgs,
			wantMsgSubstr:  "permission denied",
			wantSuggSubstr: "chmod +x",
		},
		{
			name:           "exec_format_error",
			reason:         `could not start: fork/exec ./tool: exec format error`,
			wantCode:       CodeInvalidArgs,
			wantMsgSubstr:  "exec format error",
			wantSuggSubstr: "shebang",
		},
		{
			name:           "arg_list_too_long",
			reason:         `could not start: fork/exec /usr/bin/bash: argument list too long`,
			wantCode:       CodeInvalidArgs,
			wantMsgSubstr:  "argument list too long",
			wantSuggSubstr: "stdin",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ae := StartError("typecheck-the-zjod", tc.reason)
			if ae == nil {
				t.Fatalf("StartError(%q) = nil, want %s", tc.reason, tc.wantCode)
			}
			if ae.Code != tc.wantCode {
				t.Errorf("Code = %s, want %s (err=%+v)", ae.Code, tc.wantCode, ae)
			}
			if ae.Retryable {
				t.Errorf("Retryable = true, want false")
			}
			if !strings.Contains(ae.Message, tc.wantMsgSubstr) {
				t.Errorf("Message = %q, want substring %q", ae.Message, tc.wantMsgSubstr)
			}
			if !strings.Contains(ae.Suggestion, tc.wantSuggSubstr) {
				t.Errorf("Suggestion = %q, want substring %q", ae.Suggestion, tc.wantSuggSubstr)
			}
		})
	}

	// Genuine infrastructure / internal start failures stay nil so callers keep INTERNAL.
	for _, internalReason := range []string{
		"could not start: unexpected cgroup failure",
		"could not start: context canceled",
		"lost isolation",
	} {
		if ae := StartError("c1", internalReason); ae != nil {
			t.Errorf("StartError(%q) = %+v, want nil (keep INTERNAL)", internalReason, ae)
		}
	}
}
