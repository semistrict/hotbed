package macworker

// Pinned is the machined hotbed's daemon runs a Mac's worker on: a cladefs
// release's (its release workflow's machined-macos job), pinned by SHA-256
// alongside its matching arm64 guest kernel so machined and kernel always roll
// together.
var Pinned = Release{
	Tag:      "cladefs-a0f7910e",
	Machined: Asset{Name: "machined-darwin-arm64", SHA256: "573ae372e53b94cfaee1776d3c0e82454429d4c268ed8e50a1d1a7fd4641a510"},
	Helper:   Asset{Name: "machined-vm-darwin-arm64", SHA256: "efaeec426acfbec9072ca8d2a3add1608acd1a3b8f22702e035958fef172ebf9"},
	Kernel:   Asset{Name: "Image-linux-arm64", SHA256: "0c60f0650d6ab6952e9f840de17dccc7fafa6fc6c6dc00568d35c4d92cbfea21"},
}
