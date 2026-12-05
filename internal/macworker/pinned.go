package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-d2da6d98",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "90359790c40daea2de4b63ca596b85ca1952bf961c233f4395205f187971915c"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "3422d7cb73cdda25573f9ebe9f158bd6febe764913b40a6a54de6b11a7bf1460"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "0c60f0650d6ab6952e9f840de17dccc7fafa6fc6c6dc00568d35c4d92cbfea21"},
}
