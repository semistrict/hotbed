//go:build linux

package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semistrict/hotbed/internal/statedir"
)

func TestReconcileManagedHostWritesAndReloadsOnlyOnChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	unitDir := filepath.Join(root, "systemd")
	setupBin := filepath.Join(root, "sbin", "hotbed-setup-host")
	cladefsTOML := filepath.Join(root, "etc", "cladefs.toml")

	var cmds []string
	env := managedHostEnv{
		unitDir:      unitDir,
		setupHostBin: setupBin,
		cladefsTOML:  cladefsTOML,
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			return nil, nil
		},
	}

	managed := &statedir.ManagedHostConfig{
		DataRoots:      []string{"/var/lib/cladefsd", "/mnt/cladefs0/cladefsd"},
		ServiceName:    "hotbed-worker.service",
		CladefsdBin:    "/usr/local/bin/machined",
		CladefsdSvc:    "machined.service",
		FirecrackerBin: "/usr/local/bin/firecracker",
	}
	vmCfg := statedir.VMConfig{
		Enabled: true,
		Default: true,
	}

	// First run creates all managed files and triggers daemon-reload.
	if err := reconcileManagedHostWith(t.Context(), "/var/lib/hotbed/worker", "/usr/local/bin/hotbed", managed, vmCfg, env); err != nil {
		t.Fatalf("first reconcileManagedHostWith: %v", err)
	}
	if !slices.Equal(cmds, []string{"systemctl daemon-reload"}) {
		t.Fatalf("first run cmds = %v, want [systemctl daemon-reload]", cmds)
	}
	machinedUnit, err := os.ReadFile(filepath.Join(unitDir, "machined.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExecStartPre=+" + setupBin,
		"--cladefs-config " + cladefsTOML,
		"ReadWritePaths=/var/lib/cladefsd /mnt/cladefs0/cladefsd",
		"User=root",
		"Group=root",
		"OOMScoreAdjust=600",
		"IOSchedulingClass=best-effort",
		"IOSchedulingPriority=7",
		"CAP_SYS_ADMIN",
		"CAP_SETUID",
		"CAP_SETGID",
		"CAP_MKNOD",
		"CAP_SYS_PTRACE",
	} {
		if !strings.Contains(string(machinedUnit), want) {
			t.Fatalf("machined.service missing %q:\n%s", want, machinedUnit)
		}
	}
	for _, slice := range []string{"cladefs.slice", "hotbedworker.slice"} {
		b, err := os.ReadFile(filepath.Join(unitDir, slice))
		if err != nil {
			t.Fatalf("read %s: %v", slice, err)
		}
		if !strings.Contains(string(b), "CPUWeight=1") || !strings.Contains(string(b), "IOWeight=1") {
			t.Fatalf("%s missing low CPU/IO weights:\n%s", slice, b)
		}
	}
	workerUnit, err := os.ReadFile(filepath.Join(unitDir, "hotbed-worker.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Slice=hotbedworker.slice",
		"ExecStart=/usr/local/bin/hotbed serve /var/lib/hotbed/worker",
		"OOMScoreAdjust=800",
		"Nice=10",
		"IOSchedulingClass=best-effort",
		"IOSchedulingPriority=7",
		"CPUWeight=1",
		"IOWeight=1",
	} {
		if !strings.Contains(string(workerUnit), want) {
			t.Fatalf("worker unit missing %q:\n%s", want, workerUnit)
		}
	}

	// Second identical run is a complete no-op (zero systemctl invocations).
	cmds = nil
	if err := reconcileManagedHostWith(t.Context(), "/var/lib/hotbed/worker", "/usr/local/bin/hotbed", managed, vmCfg, env); err != nil {
		t.Fatalf("second reconcileManagedHostWith: %v", err)
	}
	if len(cmds) != 0 {
		t.Fatalf("second run cmds = %v, want none", cmds)
	}
}
