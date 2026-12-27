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
