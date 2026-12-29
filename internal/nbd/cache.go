package nbd

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// DefaultChunkSize is the aligned read-through chunk size for NBD caches (256 KiB).
	// Sized to cut Cladefsd.ReadVersion RPC round-trips by 4x on 250-350 MiB ext4 rootfs images.
	DefaultChunkSize = 256 << 10
	// DefaultMaxCacheBytes caps per-reader cached bytes in worker memory (512 MiB).
	DefaultMaxCacheBytes = 512 << 20
	// DefaultSharedCacheBytes caps worker-wide shared NBD cached bytes across all
	// immutable CladeFS rootfs snapshots (1 GiB).
	DefaultSharedCacheBytes = 1 << 30

	sharedFetchTimeout = 60 * time.Second
)

type chunkKey struct {
	scope    string
	chunkIdx int64
}

type cacheEntry struct {
	key  chunkKey
	data []byte
}

type inflightChunk struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	data    []byte
	err     error
}

// SharedCache is a bounded, worker-wide LRU chunk cache with per-(scope, chunk)
// singleflight deduplication. Multiple NBD exports for the same immutable snapshot
// scope (e.g. concurrent shards or consecutive L0 runs on the same worker) share
// cached chunks in memory within one strict byte cap.
type SharedCache struct {
	chunkSize int64
	maxBytes  int64

	mu       sync.Mutex
	closed   bool
	curBytes int64
	lru      *list.List
	entries  map[chunkKey]*list.Element
	inflight map[chunkKey]*inflightChunk
	wg       sync.WaitGroup
}

// NewSharedCache creates a bounded shared LRU chunk cache. Zero chunkSize or
// maxBytes uses DefaultChunkSize / DefaultSharedCacheBytes. If maxBytes is
// smaller than chunkSize, chunkSize is clamped down so the cache never exceeds
// the requested byte cap (#8235).
func NewSharedCache(chunkSize, maxBytes int64) *SharedCache {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if maxBytes <= 0 {
		maxBytes = DefaultSharedCacheBytes
	}
	if chunkSize > maxBytes {
		chunkSize = maxBytes
	}
	return &SharedCache{
		chunkSize: chunkSize,
		maxBytes:  maxBytes,
		lru:       list.New(),
		entries:   make(map[chunkKey]*list.Element),
		inflight:  make(map[chunkKey]*inflightChunk),
	}
}

// Reader returns a BlockReader backed by c under the immutable cache scope
// (for example, "tenant/cell@version").
func (c *SharedCache) Reader(scope string, base BlockReader) *CachedReader {
	return &CachedReader{
		cache: c,
		scope: scope,
		base:  base,
		size:  base.Size(),
	}
}

// Purge evicts all currently cached chunks from memory.
func (c *SharedCache) Purge() {
	c.mu.Lock()
	c.lru.Init()
	clear(c.entries)
	c.curBytes = 0
	c.mu.Unlock()
}

// Close cancels all in-flight backend fetches, purges cached chunks, and waits
// for every background fetch goroutine to finish so callers (e.g. cladefsd
// upgrade drain) never observe stray ReadVersion RPCs after teardown (#8234).
func (c *SharedCache) Close() {
	c.mu.Lock()
	c.closed = true
	for _, fl := range c.inflight {
		fl.cancel()
	}
	c.lru.Init()
	clear(c.entries)
	c.curBytes = 0
	c.mu.Unlock()
	c.wg.Wait()
}

// LenBytes returns the total bytes currently held in the cache.
func (c *SharedCache) LenBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curBytes
}

func (c *SharedCache) getChunk(ctx context.Context, scope string, base BlockReader, size, idx int64) ([]byte, error) {
	key := chunkKey{scope: scope, chunkIdx: idx}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, context.Canceled
	}
	if el, ok := c.entries[key]; ok {
		c.lru.MoveToFront(el)
		data := el.Value.(*cacheEntry).data
		c.mu.Unlock()
		return data, nil
	}
	fl, joined := c.inflight[key]
	if joined {
		fl.waiters++
		c.mu.Unlock()
	} else {
		fctx, cancel := context.WithTimeout(context.Background(), sharedFetchTimeout)
		fl = &inflightChunk{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		c.inflight[key] = fl
		c.wg.Add(1)
		c.mu.Unlock()

		// Decouple the shared singleflight fetch from any single caller's cancellation
		// while still cancelling immediately once the last waiter exits or Close() runs (#8234).
		go func() {
			defer c.wg.Done()
			defer cancel()

			chunkStart := idx * c.chunkSize
			chunkLen := min(c.chunkSize, size-chunkStart)
			buf := make([]byte, chunkLen)
			n, err := base.ReadAt(fctx, buf, chunkStart)
			if err != nil && !(err == io.EOF && int64(n) == chunkLen) {
				c.mu.Lock()
				fl.err = err
				if c.inflight[key] == fl {
					delete(c.inflight, key)
				}
				close(fl.done)
				c.mu.Unlock()
				return
			}
			buf = buf[:n]

			c.mu.Lock()
			fl.data = buf
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			if !c.closed && int64(len(buf)) <= c.maxBytes {
				if el, ok := c.entries[key]; ok {
					ent := el.Value.(*cacheEntry)
					c.curBytes += int64(len(buf)) - int64(len(ent.data))
					ent.data = buf
					c.lru.MoveToFront(el)
				} else {
					el := c.lru.PushFront(&cacheEntry{key: key, data: buf})
					c.entries[key] = el
					c.curBytes += int64(len(buf))
				}
				for c.curBytes > c.maxBytes {
					back := c.lru.Back()
					if back == nil {
						break
					}
					evicted := back.Value.(*cacheEntry)
					delete(c.entries, evicted.key)
					c.curBytes -= int64(len(evicted.data))
					c.lru.Remove(back)
				}
			}
			close(fl.done)
			c.mu.Unlock()
		}()
	}

	select {
	case <-fl.done:
		return fl.data, fl.err
	case <-ctx.Done():
		c.mu.Lock()
		fl.waiters--
		if fl.waiters == 0 {
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			fl.cancel()
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// CachedReader wraps an immutable BlockReader with a bounded LRU chunk cache
// and singleflight deduplication so concurrent NBD clients (e.g. parallel
// falsim _explore-worker processes) fetch each chunk once.
type CachedReader struct {
	cache *SharedCache
	scope string
	base  BlockReader
	size  int64
}

// NewCachedReader wraps base with a private read-through LRU cache. Zero
// chunkSize or maxBytes uses DefaultChunkSize / DefaultMaxCacheBytes.
func NewCachedReader(base BlockReader, chunkSize, maxBytes int64) *CachedReader {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCacheBytes
	}
	return NewSharedCache(chunkSize, maxBytes).Reader("", base)
}

func (c *CachedReader) Size() int64 { return c.size }

func (c *CachedReader) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("nbd cache: negative offset %d", off)
	}
	if off >= c.size || len(p) == 0 {
		return 0, io.EOF
	}
	want := len(p)
	if off+int64(want) > c.size {
		want = int(c.size - off)
	}
	done := 0
	for done < want {
		pos := off + int64(done)
		chunkIdx := pos / c.cache.chunkSize
		chunkOff := int(pos % c.cache.chunkSize)
		chunk, err := c.cache.getChunk(ctx, c.scope, c.base, c.size, chunkIdx)
		if err != nil {
			return done, err
		}
		avail := len(chunk) - chunkOff
		if avail <= 0 {
			return done, io.EOF
		}
		n := min(want-done, avail)
		copy(p[done:done+n], chunk[chunkOff:chunkOff+n])
		done += n
	}
	if done < len(p) {
		return done, io.EOF
	}
	return done, nil
}
