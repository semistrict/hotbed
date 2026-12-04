package reapi

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"
)

// defaultDirCacheBytes bounds the parsed Directory cache by the protos' wire
// size. A Chromium input root is a few thousand Directory protos sharing most
// of their subtrees across actions, so this holds a whole build's trees.
const defaultDirCacheBytes = 64 << 20

// ErrInvalidDirectory reports a CAS blob that does not parse as a Directory.
var ErrInvalidDirectory = errors.New("reapi: invalid Directory proto")

// GetDirectory returns the parsed Directory proto stored under d, from a
// bounded in-memory LRU before L1/R2. Every action used to re-read and
// re-unmarshal the same sysroot and toolchain Directory protos.
//
// The returned Directory is shared with other callers and must not be mutated.
func (c *CAS) GetDirectory(ctx context.Context, d *re.Digest) (*re.Directory, error) {
	if err := ValidateDigest(d); err != nil {
		return nil, err
	}
	key := digestKey(d)
	if dir, ok := c.dirs.get(key); ok {
		return dir, nil
	}
	raw, err := c.GetBytes(ctx, d)
	if err != nil {
		return nil, err
	}
	dir := &re.Directory{}
	if err := proto.Unmarshal(raw, dir); err != nil {
		return nil, fmt.Errorf("%w %s/%d: %v", ErrInvalidDirectory, d.Hash, d.SizeBytes, err)
	}
	c.dirs.add(key, dir, d.SizeBytes)
	return dir, nil
}

// dirCache is an LRU of parsed Directory protos bounded by their wire bytes.
type dirCache struct {
	mu       sync.Mutex
	maxBytes int64
	bytes    int64
	order    *list.List // front = most recently used; values are *dirCacheEntry
	items    map[string]*list.Element
}

type dirCacheEntry struct {
	key  string
	dir  *re.Directory
	size int64
}

func newDirCache(maxBytes int64) *dirCache {
	return &dirCache{
		maxBytes: maxBytes,
		order:    list.New(),
		items:    make(map[string]*list.Element),
	}
}

func (c *dirCache) get(key string) (*re.Directory, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*dirCacheEntry).dir, true
}

func (c *dirCache) add(key string, dir *re.Directory, size int64) {
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&dirCacheEntry{key: key, dir: dir, size: size})
	c.bytes += size
	for c.bytes > c.maxBytes {
		oldest := c.order.Back()
		ent := oldest.Value.(*dirCacheEntry)
		c.order.Remove(oldest)
		delete(c.items, ent.key)
		c.bytes -= ent.size
	}
}
