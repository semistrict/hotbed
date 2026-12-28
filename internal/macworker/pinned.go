package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-3973a507",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "506e30841e5f546c560a82d6c0d366fb7fc6f44509b4c361d1d8acaa49eac6c4"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "083bd17fb7cb2fc5105fce2563cae423d06ff2464f51443e402f660fa74c23fa"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "b4ccc808387716b50144f4df410115b201068d8003888bbd00f01ab819b52d18"},
}
