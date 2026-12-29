package nbd

import (
	"container/list"
	"context"
	"fmt"
	"io"
	"sync"
)

const (
	// DefaultChunkSize is the aligned read-through chunk size for CachedReader (64 KiB).
	DefaultChunkSize = 64 << 10
	// DefaultMaxCacheBytes caps per-export cached bytes in worker memory (64 MiB).
	DefaultMaxCacheBytes = 64 << 20
)

type cacheEntry struct {
	chunkIdx int64
	data     []byte
}

type inflightChunk struct {
	done chan struct{}
	data []byte
	err  error
}

// CachedReader wraps an immutable BlockReader with a bounded LRU chunk cache
// and singleflight deduplication so concurrent NBD clients (e.g. parallel
// falsim _explore-worker processes) fetch each 64 KiB chunk once.
type CachedReader struct {
	base      BlockReader
	size      int64
	chunkSize int64
	maxChunks int

	mu       sync.Mutex
	lru      *list.List
	entries  map[int64]*list.Element
	inflight map[int64]*inflightChunk
}

// NewCachedReader wraps base with a read-through LRU cache. Zero chunkSize or
// maxBytes uses DefaultChunkSize / DefaultMaxCacheBytes.
func NewCachedReader(base BlockReader, chunkSize, maxBytes int64) *CachedReader {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCacheBytes
	}
	maxChunks := int(maxBytes / chunkSize)
	if maxChunks < 1 {
		maxChunks = 1
	}
	return &CachedReader{
		base:      base,
		size:      base.Size(),
		chunkSize: chunkSize,
		maxChunks: maxChunks,
		lru:       list.New(),
		entries:   make(map[int64]*list.Element),
		inflight:  make(map[int64]*inflightChunk),
	}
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
		chunkIdx := pos / c.chunkSize
		chunkOff := int(pos % c.chunkSize)
		chunk, err := c.getChunk(ctx, chunkIdx)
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

func (c *CachedReader) getChunk(ctx context.Context, idx int64) ([]byte, error) {
	c.mu.Lock()
	if el, ok := c.entries[idx]; ok {
		c.lru.MoveToFront(el)
		data := el.Value.(*cacheEntry).data
		c.mu.Unlock()
		return data, nil
	}
	if fl, ok := c.inflight[idx]; ok {
		c.mu.Unlock()
		select {
		case <-fl.done:
			return fl.data, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &inflightChunk{done: make(chan struct{})}
	c.inflight[idx] = fl
	c.mu.Unlock()

	chunkStart := idx * c.chunkSize
	chunkLen := min(c.chunkSize, c.size-chunkStart)
	buf := make([]byte, chunkLen)
	n, err := c.base.ReadAt(ctx, buf, chunkStart)
	if err != nil && !(err == io.EOF && int64(n) == chunkLen) {
		c.mu.Lock()
		fl.err = err
		delete(c.inflight, idx)
		close(fl.done)
		c.mu.Unlock()
		return nil, err
	}
	buf = buf[:n]

	c.mu.Lock()
	fl.data = buf
	delete(c.inflight, idx)
	if el, ok := c.entries[idx]; ok {
		el.Value.(*cacheEntry).data = buf
		c.lru.MoveToFront(el)
	} else {
		el := c.lru.PushFront(&cacheEntry{chunkIdx: idx, data: buf})
		c.entries[idx] = el
		for c.lru.Len() > c.maxChunks {
			back := c.lru.Back()
			if back == nil {
				break
			}
			evicted := back.Value.(*cacheEntry)
			delete(c.entries, evicted.chunkIdx)
			c.lru.Remove(back)
		}
	}
	close(fl.done)
	c.mu.Unlock()
	return buf, nil
}
