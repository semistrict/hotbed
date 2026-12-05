package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-a880968f",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "4b506af5dde528457a738671e2e0b9e4b03be7e6c7b70b788d7a0c88c0c9251b"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "2a8a7e6707d70c2d4e387896d6d516374707b1731794b734b489847043fd3946"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "191db0435702d56f0494f9f0c07ed0ab179df2e63b2985b55d5a4198650417e1"},
}
