package hostunit

import (
	"strings"
	"testing"
)

func TestRenderCladefsTOMLPeerSiteAndStandaloneZeroIngress(t *testing.T) {
	// Standalone zero-ingress node: [peers].site set without address or tls_dir.
	standalone, err := RenderCladefsTOML(CladefsTOMLOptions{
		BucketURL: "s3://hotbed-cladefs",
		PeerSite:  "vultr-cdg",
	})
	if err != nil {
		t.Fatalf("RenderCladefsTOML standalone: %v", err)
	}
	if !strings.Contains(standalone, "[peers]\nsite = \"vultr-cdg\"\n") {
		t.Fatalf("standalone TOML missing [peers].site:\n%s", standalone)
	}
	if strings.Contains(standalone, "address =") || strings.Contains(standalone, "tls_dir =") {
		t.Fatalf("standalone TOML must omit address/tls_dir:\n%s", standalone)
	}

	// Intra-DC peering node: site + address + tls_dir.
	peered, err := RenderCladefsTOML(CladefsTOMLOptions{
		BucketURL:   "s3://hotbed-cladefs",
		PeerSite:    "home-lan",
		PeerAddress: "100.73.156.10:9185",
		PeerTLS:     "/etc/cladefs/peer-tls",
	})
	if err != nil {
		t.Fatalf("RenderCladefsTOML peered: %v", err)
	}
	for _, want := range []string{
		"[peers]\n",
		`site = "home-lan"`,
		`address = "100.73.156.10:9185"`,
		`tls_dir = "/etc/cladefs/peer-tls"`,
	} {
		if !strings.Contains(peered, want) {
			t.Fatalf("peered TOML missing %q:\n%s", want, peered)
		}
	}
}
