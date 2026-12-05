package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-73ead7cf",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "1c761c712b7200a718bf219d3cda1e0c72e4d0c92142bf4e014a593c4e37d24e"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "52c090f5020ad7cbf49cdacce58cfc36e74caf2a586b67373b6db1ee22562913"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "191db0435702d56f0494f9f0c07ed0ab179df2e63b2985b55d5a4198650417e1"},
}
