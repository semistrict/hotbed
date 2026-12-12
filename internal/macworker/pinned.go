package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-060052b7",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "c7e244f3a56c26b305f15e1bb8c4c978013456a1e81fb2453ed44eff26914556"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "1f3486c98f6a5084c8eed7808cfc28c00956240ca52f4d39b69d001679f5752e"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "0c60f0650d6ab6952e9f840de17dccc7fafa6fc6c6dc00568d35c4d92cbfea21"},
}
