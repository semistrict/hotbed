package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-7740399e",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "a65bf4344a9a6b59a55281df6608673162ad2dea8783cae9eca7ea45a4e0e626"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "138b57ff5160f227fef55fca8a8671b35b9b64749a47979dcf01aaf5ba5dfd03"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "a2ecce20e0a59849c43cb58b8166dfcb14fb662841276e148476b3a1fb4f066a"},
}
