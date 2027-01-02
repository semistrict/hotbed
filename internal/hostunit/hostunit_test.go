package hostunit

import (
	"strings"
	"testing"
)

func TestRenderCladefsTOMLPeerSiteAndStandaloneZeroIngress(t *testing.T) {
	// Standalone zero-ingress node: [peers].site without address or tls_dir.
	standalone, err := RenderCladefsTOML(CladefsTOMLOptions{
		BucketURL: "s3://hotbed-cladefs",
	})
	if err != nil {
		t.Fatalf("RenderCladefsTOML standalone: %v", err)
	}
	if !strings.Contains(standalone, "[peers]\nsite = \"hotbed\"\n") {
		t.Fatalf("standalone TOML missing [peers].site:\n%s", standalone)
	}
	if strings.Contains(standalone, "address =") || strings.Contains(standalone, "tls_dir =") {
		t.Fatalf("standalone TOML must omit address/tls_dir:\n%s", standalone)
	}

	// Peering node: site + address + tls_dir.
	peered, err := RenderCladefsTOML(CladefsTOMLOptions{
		BucketURL:   "s3://hotbed-cladefs",
		PeerAddress: "100.73.156.10:9185",
		PeerTLS:     "/etc/cladefs/peer-tls",
	})
	if err != nil {
		t.Fatalf("RenderCladefsTOML peered: %v", err)
	}
	for _, want := range []string{
		"[peers]\n",
		`site = "hotbed"`,
		`address = "100.73.156.10:9185"`,
		`tls_dir = "/etc/cladefs/peer-tls"`,
	} {
		if !strings.Contains(peered, want) {
			t.Fatalf("peered TOML missing %q:\n%s", want, peered)
		}
	}
}

func TestWorkerAndMachinedPriorityUnits(t *testing.T) {
	if strings.Contains(DefaultWorkerSlice, "-") {
		t.Fatalf("DefaultWorkerSlice %q must not contain '-' (systemd would nest it under a parent slice)", DefaultWorkerSlice)
	}

	workerSlice := SystemdWorkerSlice()
	for _, want := range []string{
		"[Slice]\n",
		"CPUWeight=1\n",
		"IOWeight=1\n",
		"ManagedOOMMemoryPressure=kill\n",
		"ManagedOOMMemoryPressureLimit=40%\n",
	} {
		if !strings.Contains(workerSlice, want) {
			t.Fatalf("hotbedworker.slice missing %q:\n%s", want, workerSlice)
		}
	}

	cladefsSlice := SystemdCladefsSlice()
	for _, want := range []string{"[Slice]\n", "CPUWeight=1\n", "IOWeight=1\n"} {
		if !strings.Contains(cladefsSlice, want) {
			t.Fatalf("cladefs.slice missing %q:\n%s", want, cladefsSlice)
		}
	}
	for _, forbid := range []string{"MemoryMin", "MemoryLow", "MemoryHigh", "MemoryMax", "MemorySwapMax"} {
		if strings.Contains(cladefsSlice, forbid) {
			t.Fatalf("cladefs.slice must omit %q:\n%s", forbid, cladefsSlice)
		}
	}

	workerUnit := SystemdWorkerUnit("/usr/local/bin/hotbed", "/var/lib/hotbed/worker")
	for _, want := range []string{
		"Slice=" + DefaultWorkerSlice + "\n",
		"OOMScoreAdjust=800\n",
		"Nice=10\n",
		"IOSchedulingClass=best-effort\n",
		"IOSchedulingPriority=7\n",
		"CPUWeight=1\n",
		"IOWeight=1\n",
	} {
		if !strings.Contains(workerUnit, want) {
			t.Fatalf("hotbed-worker.service missing %q:\n%s", want, workerUnit)
		}
	}

	dropIn := SystemdWorkerPriorityDropIn()
	for _, want := range []string{
		"[Service]\n",
		"Slice=" + DefaultWorkerSlice + "\n",
		"OOMScoreAdjust=800\n",
		"Nice=10\n",
		"IOSchedulingClass=best-effort\n",
		"IOSchedulingPriority=7\n",
		"CPUWeight=1\n",
		"IOWeight=1\n",
	} {
		if !strings.Contains(dropIn, want) {
			t.Fatalf("worker priority drop-in missing %q:\n%s", want, dropIn)
		}
	}

	machinedUnit := SystemdMachinedUnit(MachinedUnitOptions{})
	for _, want := range []string{
		"Slice=cladefs.slice\n",
		"OOMScoreAdjust=600\n",
		"IOSchedulingClass=best-effort\n",
		"IOSchedulingPriority=7\n",
	} {
		if !strings.Contains(machinedUnit, want) {
			t.Fatalf("machined.service missing %q:\n%s", want, machinedUnit)
		}
	}
	if strings.Contains(machinedUnit, "OOMScoreAdjust=-") {
		t.Fatalf("machined.service must not protect itself with negative OOMScoreAdjust:\n%s", machinedUnit)
	}
	// machined.service must not set Nice= because benchmark VMs spawned by
	// machined inherit its nice value and require nice 0 in benchSlice.
	if strings.Contains(machinedUnit, "Nice=") {
		t.Fatalf("machined.service must omit Nice=:\n%s", machinedUnit)
	}
}
