package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-3752f7e6",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "1c53f5bab216c215f8801cf7d6b9a1cf3ab71b368e0b96ce74764d4cd7064a45"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "c33289983da2de69a2439fad4747b2acd8f96e2ee77e44afbf176e30554e586c"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "8ce3dfea641f37aa3bee5690060571c1c669e081b26a7ae0c3ac992aa6d9c41e"},
}
