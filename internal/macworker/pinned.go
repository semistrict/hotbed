package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-78575dda",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "8d947c95eb06ffe2d0623a6cb35c29d673a0beb4e5f453576504a55762a90a11"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "55d7435249af06f4c92eb0c4fa433722c78db16acd196d1323103d5acd30a5e9"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "1d7073aacebefb68891ae42b0af910a99ac4889ed1059dd734c65c22e97e6920"},
}
