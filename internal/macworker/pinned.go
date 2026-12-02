package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-731a4c52",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "1b4083b6569eb69731e4c67b57c33e40b5fc59af407089f6caabd39712c10ef3"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "eb6e3966eb108dad504ad3781f86d41e01ba5c83d8f9dcd5ec05201ddc0b601b"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "01012607d5a9743491d6be8cefa14ad8dfc8769bd6ccf29cdcba66b16ebdfbd1"},
}
