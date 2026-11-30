package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-63b726e6",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "2e2aa81e72274895d7868bd3c351b23fe25224589dd6dbae39d405f384bffe04"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "b06f819f2674b2c0aabcb3a79e423686b147f0f4a3ac1c146c7e841dc482c4bb"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "8f2eb1fe25812750778c067ced098115eb3b299584c5ade09cc9841cfba2bd95"},
}
