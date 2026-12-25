package apicmd

import "testing"

func TestFormatCallList(t *testing.T) {
	t.Parallel()
	got := formatCallList(map[string]any{
		"calls": []any{
			map[string]any{"sessionId": "busy-owl", "command": "run", "flags": []any{"mem"}, "outcome": "CALL_OUTCOME_COMMAND_FAILED", "startedAt": "1000", "endedAt": "251000", "commandId": "tests-ab12"},
			map[string]any{"sessionId": "cub", "command": "", "outcome": "CALL_OUTCOME_KILLED", "startedAt": "1000"},
		},
		"more": 3.0,
	})
	at := Clock(1000)
	want := at + "  busy-owl  command-failed  4m10s  run --mem -> tests-ab12\n" +
		at + "  cub       killed          -      (no command)\n" +
		"(+3 older, not shown: --limit)\n"
	if got != want {
		t.Errorf("call ls prints\n%s\nwant\n%s", got, want)
	}
}

func TestFormatCallStatsOfNone(t *testing.T) {
	t.Parallel()
	if got := formatCallStats(map[string]any{}); got != "(no calls)\n" {
		t.Errorf("call stats of none prints %q", got)
	}
}
