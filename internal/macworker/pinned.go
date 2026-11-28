package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256.
var Pinned = Release{
	Tag:      "cladefs-2fb56dc7",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "aa04355a2521f5135afe0ffbf95da4934f61a84c9a2a6a9726701c63c2456836"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "a529dae8b547bbf26a3b328a3082d721b6cf003362ca12d0ef4d1051d37e5b46"},
}
