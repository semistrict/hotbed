package worker

import (
	"slices"
	"strings"
	"testing"
)

func TestParseLegacyCladefsdServiceAndRenderMachined(t *testing.T) {
	t.Parallel()
	const ubu1Unit = `[Unit]
Description=cladefs extent daemon (cladefsd)
After=network-online.target tailscaled.service mnt-fxdax\x2dscratch.mount mnt-fxdax\x2dscratch\x2dnvme1.mount
Wants=network-online.target
RequiresMountsFor=/mnt/fxdax-scratch /mnt/fxdax-scratch-nvme1

[Service]
Type=exec
Slice=cladefs.slice
User=cladefsd
Group=cladefsd
Environment=CLADEFSD_ROOTS=/mnt/fxdax-scratch/cladefsd/cells:/mnt/fxdax-scratch-nvme1/cladefsd/cells
Environment=CLADEFSD_EPHEMERAL=/mnt/fxdax-scratch/cladefsd/ephemeral
Environment=CLADEFSD_PEER_ADDRESS=100.73.156.10:9185
Environment=CLADEFSD_PEER_TLS=/etc/cladefs/peer-tls
Environment=CLADEFSD_METRICS=127.0.0.1:9184
Environment=CLADEFSD_DRAIN=60
`
	got := parseLegacyCladefsdService(ubu1Unit)
	wantRoots := []string{"/mnt/fxdax-scratch/cladefsd", "/mnt/fxdax-scratch-nvme1/cladefsd"}
	if !slices.Equal(got.DataRoots, wantRoots) {
		t.Fatalf("DataRoots = %v, want %v", got.DataRoots, wantRoots)
	}
	if got.EphemeralJournal != "/mnt/fxdax-scratch/cladefsd/ephemeral" {
		t.Fatalf("EphemeralJournal = %q", got.EphemeralJournal)
	}
	if got.PeerAddress != "100.73.156.10:9185" || got.PeerTLS != "/etc/cladefs/peer-tls" {
		t.Fatalf("peers = (%q, %q)", got.PeerAddress, got.PeerTLS)
	}
	wantMounts := []string{"/mnt/fxdax-scratch", "/mnt/fxdax-scratch-nvme1"}
	if !slices.Equal(got.RequiresMountsFor, wantMounts) {
		t.Fatalf("RequiresMountsFor = %v, want %v", got.RequiresMountsFor, wantMounts)
	}

	bucket := bucketFromEnvFile("CLADEFSD_BUCKET=s3://hotbed-cladefs\nCLADEFSD_TOKEN=42\n")
	if bucket != "s3://hotbed-cladefs" {
		t.Fatalf("bucket = %q", bucket)
	}

	tomlText, err := renderCladefsTOML(bucket, got)
	if err != nil {
		t.Fatalf("renderCladefsTOML: %v", err)
	}
	for _, want := range []string{
		`vm_socket = "/run/machined/cladefs-vm.sock"`,
		`drain_secs = 60`,
		`url = "s3://hotbed-cladefs"`,
		`ephemeral_journal = "/mnt/fxdax-scratch/cladefsd/ephemeral"`,
		`path = "/mnt/fxdax-scratch/cladefsd"`,
		`path = "/mnt/fxdax-scratch-nvme1/cladefsd"`,
		`address = "100.73.156.10:9185"`,
		`tls_dir = "/etc/cladefs/peer-tls"`,
		`metrics = "127.0.0.1:9184"`,
	} {
		if !strings.Contains(tomlText, want) {
			t.Fatalf("cladefs.toml missing %q:\n%s", want, tomlText)
		}
	}

	unit := renderMachinedUnitFromLegacy(got, "", "", "")
	for _, want := range []string{
		`After=network-online.target local-fs.target tailscaled.service mnt-fxdax\x2dscratch.mount mnt-fxdax\x2dscratch\x2dnvme1.mount`,
		`RequiresMountsFor=/mnt/fxdax-scratch /mnt/fxdax-scratch-nvme1`,
		`User=root`,
		`Group=root`,
		`CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE`,
		`RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK AF_PACKET`,
		`ReadWritePaths=/mnt/fxdax-scratch/cladefsd /mnt/fxdax-scratch-nvme1/cladefsd /run/machined /var/lib/machined/images /sys/fs/cgroup`,
		`ReadOnlyPaths=/etc/cladefs/peer-tls`,
		`ExecStartPre=+/usr/local/sbin/hotbed-setup-host`,
		`ExecStartPre=-/bin/rm -f /run/machined/machined.sock`,
		`ExecStart=/usr/local/bin/machined --socket /run/machined/machined.sock --images /var/lib/machined/images --state /run/machined/state --helper /usr/local/bin/firecracker --cladefs-config /etc/cladefs/cladefs.toml --cgroup-base /sys/fs/cgroup/machined-vms`,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("machined.service missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "MemoryMax") {
		t.Fatalf("machined.service must omit MemoryMax:\n%s", unit)
	}
}

func TestPatchMachinedUnitCapabilities(t *testing.T) {
	t.Parallel()
	oldUnit := strings.Join([]string{
		"[Unit]",
		"Description=cladefs microVM and extent daemon (machined)",
		"",
		"[Service]",
		"Type=exec",
		"User=cladefsd",
		"Group=cladefsd",
		"SupplementaryGroups=kvm",
		"MemoryLow=4G",
		"MemoryMax=16G",
		"OOMScoreAdjust=-900",
		"AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN",
		"CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN",
		"NoNewPrivileges=yes",
		"",
	}, "\n")
	patched, changed := patchMachinedUnitCapabilities(oldUnit)
	if !changed {
		t.Fatal("expected patchMachinedUnitCapabilities to report changed=true")
	}
	for _, want := range []string{
		"User=root\n",
		"Group=root\n",
		"AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_DAC_READ_SEARCH CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\n",
		"CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_DAC_READ_SEARCH CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\n",
		"NoNewPrivileges=yes\n",
		"OOMScoreAdjust=600\n",
		"IOSchedulingClass=best-effort\n",
		"IOSchedulingPriority=7\n",
	} {
		if !strings.Contains(patched, want) {
			t.Fatalf("missing %q in patched unit:\n%s", want, patched)
		}
	}
	for _, forbid := range []string{"User=cladefsd", "Group=cladefsd", "SupplementaryGroups=kvm", "MemoryLow=", "MemoryMax=", "OOMScoreAdjust=-900"} {
		if strings.Contains(patched, forbid) {
			t.Fatalf("patched unit still contains %q:\n%s", forbid, patched)
		}
	}
	if again, changedAgain := patchMachinedUnitCapabilities(patched); changedAgain || again != patched {
		t.Fatalf("expected idempotent second call, got changed=%v:\n%s", changedAgain, again)
	}

	// Regression: a User=root unit missing AmbientCapabilities (systemd 255+
	// drops CAP_SETUID from CapEff under NoNewPrivileges + seccomp without it)
	// must have AmbientCapabilities restored.
	noAmbient := "[Service]\nUser=root\nGroup=root\nCapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\nNoNewPrivileges=yes\n"
	restored, changedNoAmb := patchMachinedUnitCapabilities(noAmbient)
	if !changedNoAmb || !strings.Contains(restored, "AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\n") {
		t.Fatalf("expected AmbientCapabilities restored (changed=%v):\n%s", changedNoAmb, restored)
	}
	if again, changedAgain := patchMachinedUnitCapabilities(restored); changedAgain || again != restored {
		t.Fatalf("expected idempotent restored unit, got changed=%v:\n%s", changedAgain, again)
	}

	// A freshly rendered unit must already satisfy the patcher with changed=false.
	fresh := renderMachinedUnitFromLegacy(legacyCladefsdConfig{DataRoots: []string{"/var/lib/cladefsd"}}, "", "", "")
	if again, changedFresh := patchMachinedUnitCapabilities(fresh); changedFresh || again != fresh {
		t.Fatalf("fresh machined.service should need no patch, got changed=%v:\n%s", changedFresh, again)
	}
}

func TestUnitHasServiceDirective(t *testing.T) {
	t.Parallel()
	const sample = `[Unit]
Slice=ignored.slice

[Service]
# Slice=commented.slice
ExecStart=/usr/local/bin/hotbed serve /var/lib/hotbed/worker
`
	if unitHasServiceDirective(sample, "Slice") {
		t.Fatal("unitHasServiceDirective reported Slice present when only in [Unit]/comment")
	}
	if !unitHasServiceDirective(sample, "ExecStart") {
		t.Fatal("unitHasServiceDirective missed ExecStart in [Service]")
	}
	withSlice := sample + "Slice=hotbedworker.slice\n"
	if !unitHasServiceDirective(withSlice, "Slice") {
		t.Fatal("unitHasServiceDirective missed Slice in [Service]")
	}
}
