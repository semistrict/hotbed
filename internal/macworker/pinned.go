package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-6f738b4e",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "6dc55015d76a3e33e84cdf840567710cd17100b3c5196911ab4ec5994e3d5042"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "eb6798f1a783f964e93be2a588f6f0f69513f6713dcf2f113dd7e4da503e97ad"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "8ce3dfea641f37aa3bee5690060571c1c669e081b26a7ae0c3ac992aa6d9c41e"},
}
