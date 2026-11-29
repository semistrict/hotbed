// Package diskhold is how much of a node's disk hotbed keeps free: the one
// threshold the worker's admission holds new work at and the cladefs daemon
// hotbed configures (a Mac's machined) keeps free, so neither fills the disk
// past the other.
package diskhold

// Percent is the share of its disk, in percent, a node keeps free. Under it
// the worker holds new work (its disk hold), and the cladefs daemon, which
// evicts its part cache to keep it free and refuses new cells once it cannot,
// keeps it as its headroom: its cache never takes the disk under the hold, and
// it refuses cells just as the worker holds the work that would make them.
const Percent = 5

// Share is Percent as a fraction of the disk.
const Share = Percent / 100.0

// CachePercent caps the part cache of the cladefs daemon hotbed configures at
// this share of its disk, however much is free: a Mac's disk is its user's
// too, and the cache is only a copy of the bucket.
const CachePercent = 10
