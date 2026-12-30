package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	hotbedv1 "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Live says whether a command in state s has yet to end: queued, running,
// or frozen (parked for memory, or paused).
func Live(s hotbedv1.CommandState) bool {
	switch s {
	case hotbedv1.CommandState_COMMAND_STATE_QUEUED, hotbedv1.CommandState_COMMAND_STATE_RUNNING,
		hotbedv1.CommandState_COMMAND_STATE_PARKED, hotbedv1.CommandState_COMMAND_STATE_PAUSED:
		return true
	}
	return false
}

// LastIntervention returns the most recent intervention on c matching kind,
// or the most recent intervention of any kind when kind is unspecified.
func LastIntervention(c *hotbedv1.Command, kind hotbedv1.InterventionKind) *hotbedv1.CommandIntervention {
	ivs := c.GetInterventions()
	for i := len(ivs) - 1; i >= 0; i-- {
		if kind == hotbedv1.InterventionKind_INTERVENTION_KIND_UNSPECIFIED || ivs[i].GetKind() == kind {
			return ivs[i]
		}
	}
	return nil
}

// ByHand is the stop or pause someone made of c that left it as it is:
// stopped (cancelled) or paused by them. It is nil when c is as it is for
// any other reason, such as its soft time limit or its end.
func ByHand(c *hotbedv1.Command) *hotbedv1.CommandIntervention {
	ivs := c.GetInterventions()
	if len(ivs) == 0 {
		return nil
	}
	last := ivs[len(ivs)-1]
	switch {
	case c.State == hotbedv1.CommandState_COMMAND_STATE_CANCELLED && last.GetKind() == hotbedv1.InterventionKind_INTERVENTION_KIND_STOP,
		c.State == hotbedv1.CommandState_COMMAND_STATE_PAUSED && last.GetKind() == hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE:
		return last
	}
	return nil
}

// PausedByHand reports whether c is currently paused because of a manual pause
// intervention (not its soft time limit).
func PausedByHand(c *hotbedv1.Command) bool {
	iv := ByHand(c)
	return iv != nil && iv.GetKind() == hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE
}

// StartedByHand reports whether c, still queued, was started by hand
// (StartCommand): it goes past what holds work on its node.
func StartedByHand(c *hotbedv1.Command) bool {
	return c.GetState() == hotbedv1.CommandState_COMMAND_STATE_QUEUED &&
		LastIntervention(c, hotbedv1.InterventionKind_INTERVENTION_KIND_START) != nil
}

// WorkspaceFailedPrefix begins the reason of a command that ended because
// its workspace failed (WorkspaceFailedReason), which the CLI reports as
// the workspace's failure, not the command's: a new run gets a new one.
const WorkspaceFailedPrefix = "its workspace failed: "

// WorkspaceFailedReason is the reason of a command that ended because its
// workspace failed for why.
func WorkspaceFailedReason(why string) string { return WorkspaceFailedPrefix + why }

// StoppedByHand reports whether c ended as cancelled because of a manual stop
// intervention.
func StoppedByHand(c *hotbedv1.Command) bool {
	iv := ByHand(c)
	return iv != nil && iv.GetKind() == hotbedv1.InterventionKind_INTERVENTION_KIND_STOP
}

// InterventionNote says what someone did to c (iv, one of its interventions),
// for its reason and for whoever waits on it: who, what they wrote, how to
// read its diagnostics, and how to resume it when paused.
func InterventionNote(c *hotbedv1.Command, iv *hotbedv1.CommandIntervention) string {
	var b strings.Builder
	b.WriteString(InterventionSummary(c.GetId(), iv))
	if iv.GetKind() == hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE {
		fmt.Fprintf(&b, " It stays paused until resumed: hotbed resume%s %s, or its page in the cockpit.", sessionFlag(c), c.GetId())
	}
	return b.String()
}

// InterventionSummary formats a factual summary of iv: who acted, their
// comment, and how to fetch diagnostics (or why diagnostics were not taken).
func InterventionSummary(commandID string, iv *hotbedv1.CommandIntervention) string {
	if iv == nil {
		return ""
	}
	var b strings.Builder
	verb := map[hotbedv1.InterventionKind]string{
		hotbedv1.InterventionKind_INTERVENTION_KIND_STOP:   "stopped",
		hotbedv1.InterventionKind_INTERVENTION_KIND_PAUSE:  "paused",
		hotbedv1.InterventionKind_INTERVENTION_KIND_RESUME: "resumed",
		hotbedv1.InterventionKind_INTERVENTION_KIND_START:  "started",
	}[iv.Kind]
	if verb == "" {
		verb = "intervened on"
	}
	fmt.Fprintf(&b, "%s by %s", verb, Who(iv.By))
	if iv.Comment != "" {
		fmt.Fprintf(&b, ": %q", iv.Comment)
	}
	b.WriteString(".")
	if iv.Diagnosed {
		fmt.Fprintf(&b, " Diagnostics taken as it %s: hotbed diagnostics %s", verb, commandID)
		if iv.DiagnosticsError != "" {
			fmt.Fprintf(&b, " (not all: %s)", iv.DiagnosticsError)
		}
		b.WriteString(".")
	} else if iv.DiagnosticsError != "" {
		fmt.Fprintf(&b, " No diagnostics: %s.", iv.DiagnosticsError)
	}
	return b.String()
}

// Who names whoever a stamp is of: an agent by its session, a person by the
// host they came from, a node acting by a rule of its own as the node.
func Who(by *hotbedv1.Stamp) string {
	switch {
	case by.GetActorKind() == hotbedv1.ActorKind_ACTOR_KIND_NODE:
		return "the node " + by.GetHost()
	case by.GetSession() != "" && by.GetHost() != "":
		return fmt.Sprintf("session %s on %s", by.Session, by.Host)
	case by.GetSession() != "":
		return "session " + by.Session
	case by.GetHost() != "":
		return by.Host
	}
	return "someone"
}

func sessionFlag(c *hotbedv1.Command) string {
	if c.GetSessionId() == "" {
		return ""
	}
	return " -s " + c.SessionId
}

// QueueExpiredPrefixBase begins every queue-expiry cancellation reason,
// regardless of whether the default 15m limit or a longer --wait limit applied.
const QueueExpiredPrefixBase = "nothing can queue for more than "

// QueueExpiredPrefix begins the reason of a command cancelled for waiting
// queued past the default 15m queue limit (the worker's maxQueueWait): no room
// came for it in time. That is the cluster being busy, not hotbed failing, so
// the client reports it as QueueExpired says.
const QueueExpiredPrefix = QueueExpiredPrefixBase + "15m"

// IsQueueExpiredReason reports whether reason indicates a command or workspace
// was cancelled for exceeding its queue wait limit.
func IsQueueExpiredReason(reason string) bool {
	return strings.HasPrefix(reason, QueueExpiredPrefixBase)
}

func formatQueueLimit(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
		if strings.HasSuffix(s, "h0m") {
			s = strings.TrimSuffix(s, "0m")
		}
	}
	return s
}

// QueueExpiredReasonFor is the reason of a command cancelled after waiting
// queued past limit, naming its last wait when there was one.
func QueueExpiredReasonFor(limit time.Duration, lastWait string) string {
	prefix := QueueExpiredPrefixBase + formatQueueLimit(limit)
	if lastWait != "" {
		return prefix + " (last wait: " + lastWait + ")"
	}
	return prefix
}

// QueueExpiredReason is the reason of a command cancelled past the default 15m
// queue limit, naming its last wait when there was one.
func QueueExpiredReason(lastWait string) string {
	return QueueExpiredReasonFor(15*time.Minute, lastWait)
}

// QueueExpired is how waiting on a run ends when it queued past the queue
// limit: NODES_BUSY, retryable, as the cluster had no room for it in time.
func QueueExpired(what, reason string) *Error {
	err := Errorf(CodeNodesBusy, "%s was cancelled: %s", what, reason).
		WithSuggestion("no node had room for it in time: run it again with a longer --wait (e.g. --wait 60m), or with --detach once a node has room to fork (hotbed node show says what holds a node)")
	err.Retryable = true
	return err
}

// CouldNotStartPrefix begins the reason of a command that failed before its
// process began executing (exec error, missing working directory, VM start
// failure, etc.).
const CouldNotStartPrefix = "could not start: "

// FormatStartErrorReason turns a command-start error (including Connect errors
// from hotbed-guestd) into a clean Command.Reason without leaking wire-level
// Connect code prefixes like "failed_precondition: ".
func FormatStartErrorReason(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Message() != "" {
		msg = ce.Message()
	}
	msg = stripStartErrorWrappers(msg)
	return CouldNotStartPrefix + msg
}

func stripStartErrorWrappers(msg string) string {
	msg = strings.TrimSpace(msg)
	for _, prefix := range []string{
		"failed_precondition: ",
		"invalid_argument: ",
		"not_found: ",
		"permission_denied: ",
	} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	for _, prefix := range []string{
		"start command: ",
		"start native host command: ",
	} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return msg
}

// StartError classifies a command-start failure reason into an actionable
// client/environment Error (such as a missing executable in workspace $PATH,
// shell syntax passed as argv[0], missing working directory, or permission
// error) rather than a generic INTERNAL placement/runtime failure. It returns
// nil for infrastructure or unknown start failures so callers still report
// those as INTERNAL.
func StartError(cmdID, reason string) *Error {
	raw, ok := strings.CutPrefix(reason, CouldNotStartPrefix)
	if !ok {
		return nil
	}
	detail := stripStartErrorWrappers(raw)
	if detail == "" {
		return nil
	}
	if strings.Contains(detail, "argv[0] is executed directly without a shell") {
		return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
			WithSuggestion(`pass separate arguments after -- (e.g. hotbed run -- cmd arg), or run through a shell with -c '...' (or -- sh -c '...')`)
	}
	if strings.Contains(detail, "executable file not found in $PATH") ||
		strings.Contains(detail, "executable file not found in %PATH%") {
		msg := fmt.Sprintf("%s could not start: %s", cmdID, detail)
		if bin, ok := parseMissingExecName(detail); ok {
			msg = fmt.Sprintf("%s could not start: executable %q not found in workspace $PATH", cmdID, bin)
		}
		return Errorf(CodeNotFound, "%s", msg).
			WithSuggestion("install it in the repo's .hotbed/steps with `hotbed step add NAME -- ...` (see `hotbed skills get hotbed-setup-steps`; workspace-wide PATH/env updates go in $HOTBED_ENV_DIR/NAME.env), or check `hotbed step ls`")
	}
	if strings.HasPrefix(detail, "working directory ") && strings.HasSuffix(detail, " does not exist") {
		return Errorf(CodeNotFound, "%s could not start: %s", cmdID, detail).
			WithSuggestion("check that the repo or working directory exists in the workspace (drop --no-sync on a --fresh workspace, or inspect with `hotbed workspace ls`)")
	}
	if strings.HasPrefix(detail, "working directory ") && strings.HasSuffix(detail, " is not a directory") {
		return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
			WithSuggestion("check that the working directory path in the workspace is a directory")
	}
	if strings.HasPrefix(detail, "fork/exec ") || strings.HasPrefix(detail, "exec: ") {
		switch {
		case strings.Contains(detail, "no such file or directory"):
			return Errorf(CodeNotFound, "%s could not start: %s", cmdID, detail).
				WithSuggestion("check that the executable path exists in the workspace, or install the tool via .hotbed/steps (`hotbed step add NAME -- ...`; see `hotbed skills get hotbed-setup-steps`)")
		case strings.Contains(detail, "permission denied"):
			return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
				WithSuggestion("ensure the executable has execute permission (`chmod +x`) in the workspace")
		case strings.Contains(detail, "exec format error"):
			return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
				WithSuggestion("check that the binary matches the workspace architecture or starts with a valid #! shebang")
		case strings.Contains(detail, "is a directory"), strings.Contains(detail, "not a directory"):
			return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
				WithSuggestion("pass an executable file path rather than a directory")
		case strings.Contains(detail, "argument list too long"):
			return Errorf(CodeInvalidArgs, "%s could not start: %s", cmdID, detail).
				WithSuggestion("shorten the command arguments or pass large inputs via a file or stdin")
		}
	}
	return nil
}

// parseMissingExecName extracts the binary name from Go's exec.Error format:
// `exec: "pnpm": executable file not found in $PATH`.
func parseMissingExecName(detail string) (string, bool) {
	rest, ok := strings.CutPrefix(detail, `exec: "`)
	if !ok {
		return "", false
	}
	end := strings.Index(rest, `": `)
	if end <= 0 {
		return "", false
	}
	return rest[:end], true
}
