package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-4d4e5f60",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "88d00fda6cc7b6706fc2b03ffbf8096c0a8e4cb1e458a4eae74f623cf17ec2ea"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "621feeac764fa0f6226614b3f055c5dcb1e66129d6c94353821f2f08715b2a97"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "5fae0bef242db661db2984a50d7663f949b4412440abc999f4b6ed3ca52f445f"},
}
