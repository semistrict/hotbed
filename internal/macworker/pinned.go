package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-04fddf39",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "ed85db2d222e422f7f0bcd62832c91abc896817fc1ed98bff7fed57d25dc2b94"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "dd94219692452b5557d9db9d641404517b03525d8f6bd9bc4935c66ea5279965"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "f831ca3bed315e618b0db751248776c89ddc7527b97cf30851c688200062ef01"},
}
