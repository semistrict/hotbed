package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-3965e6b6",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "129e65c4d9232256648460d8b4eb72b81618498c5b6a6235e6b4f132755c97c3"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "406f66c40d05f88e4a68a6dbb1859702e48fb270dcff932ee055bf8d72342f5d"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "4af98b44b1cd436de665c1c693d55887ef0451b7bf28671b85db6c1fcfdc0881"},
}
