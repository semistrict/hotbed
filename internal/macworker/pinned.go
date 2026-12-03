package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-b6e25866",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "00d1b15db62becd1b259de4d0740b4d4d52b9a9cb4ad43222bf51152aec482a4"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "27dac446c08945d27ad53f7709c9558a9e5c917cd61af1852bebfc746ec0f65a"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "af1a3348d6df56fcd72c3e04b3131c59ab41ee1deb0082c678d8d2f96714de90"},
}
