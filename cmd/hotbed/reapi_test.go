package main

import (
	"strings"
	"testing"
)

func TestREAPICLI(t *testing.T) {
	t.Parallel()
	c := newFleet(t, 1)

	// 1. Configure cluster-wide REAPI settings via `hotbed config set`.
	var cfgOut struct {
		Reapi struct {
			Enabled        bool   `json:"enabled"`
			MaxConcurrency int32  `json:"maxConcurrency"`
			R2Prefix       string `json:"r2Prefix"`
			CacheTtlDays   int32  `json:"cacheTtlDays"`
		} `json:"reapi"`
	}
	c.okIn(`{"reapi":{"enabled":true,"maxConcurrency":24,"r2Prefix":"_reapi/v2","cacheTtlDays":10}}`, &cfgOut, "config", "set")
	if !cfgOut.Reapi.Enabled || cfgOut.Reapi.MaxConcurrency != 24 || cfgOut.Reapi.R2Prefix != "_reapi/v2" || cfgOut.Reapi.CacheTtlDays != 10 {
		t.Fatalf("config set reapi = %+v", cfgOut.Reapi)
	}

	// 2. Inspect cluster REAPI status (`hotbed reapi status`).
	var stOut struct {
		GuestEndpoint string `json:"guestEndpoint"`
		R2Prefix      string `json:"r2Prefix"`
		CacheTtlDays  int32  `json:"cacheTtlDays"`
		Workers       []struct {
			Hostname string `json:"hostname"`
		} `json:"workers"`
	}
	c.ok(&stOut, "reapi", "status")
	if stOut.GuestEndpoint != "127.0.0.1:8980" || stOut.R2Prefix != "_reapi/v2" || stOut.CacheTtlDays != 10 {
		t.Fatalf("reapi status = %+v", stOut)
	}
	if len(stOut.Workers) != 1 {
		t.Fatalf("expected 1 worker in reapi status, got %+v", stOut.Workers)
	}

	// Plain-text formatting smoke test.
	code, txt, stderr := c.hotbed("reapi", "status")
	if code != 0 || !strings.Contains(txt, "REAPI v2 distributed builds:") || !strings.Contains(txt, "127.0.0.1:8980") {
		t.Fatalf("unexpected reapi status text (code=%d stderr=%q):\n%s", code, stderr, txt)
	}

	// 3. Dry-run R2 cache sweep (`hotbed reapi gc --dry-run`).
	var gcOut struct {
		DryRun     bool   `json:"dryRun"`
		Prefix     string `json:"prefix"`
		MaxAgeDays int32  `json:"maxAgeDays"`
	}
	c.ok(&gcOut, "reapi", "gc", "--dry-run", "--max-age-days", "7")
	if !gcOut.DryRun || gcOut.Prefix != "_reapi/v2" || gcOut.MaxAgeDays != 7 {
		t.Fatalf("reapi gc = %+v", gcOut)
	}
	gcCode, gcTxt, gcStderr := c.hotbed("reapi", "gc", "--dry-run")
	if gcCode != 0 || !strings.Contains(gcTxt, "dry-run:") || !strings.Contains(gcTxt, "_reapi/v2") {
		t.Fatalf("unexpected reapi gc text (code=%d stderr=%q):\n%s", gcCode, gcStderr, gcTxt)
	}
}
