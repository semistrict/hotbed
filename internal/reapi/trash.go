package reapi

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

const (
	trashWorkers    = 4
	trashQueueDepth = 256
)

// trashCollector deletes discarded action directories in the background, so
// a finished action releases its slot and returns its result without waiting
// for os.RemoveAll of a tree of thousands of hardlinked inputs.
//
// discard renames a directory into root (instant, same filesystem) and queues
// it for a bounded pool of workers. A full queue deletes inline instead, so
// trash cannot outgrow the disk when deletes fall behind. Whatever a killed
// worker left in root is deleted at startup; Close drains the queue.
type trashCollector struct {
	root      string
	removeAll func(string) error

	mu      sync.Mutex
	closed  bool
	queue   chan string
	workers sync.WaitGroup
	sweeps  sync.WaitGroup
}

func newTrashCollector(root string, removeAll func(string) error) (*trashCollector, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir trash %s: %w", root, err)
	}
	t := &trashCollector{
		root:      root,
		removeAll: removeAll,
		queue:     make(chan string, trashQueueDepth),
	}
	for range trashWorkers {
		t.workers.Add(1)
		go func() {
			defer t.workers.Done()
			for p := range t.queue {
				t.remove(p)
			}
		}()
	}
	if err := t.sweep(root); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

// sweep queues every entry of dir for deletion (renaming it into root first
// when dir is not root). Queueing runs in the background so startup does not
// wait on a large backlog.
func (t *trashCollector) sweep(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("sweep %s: %w", dir, err)
	}
	if len(entries) == 0 {
		return nil
	}
	paths := make([]string, 0, len(entries))
	for _, ent := range entries {
		p := filepath.Join(dir, ent.Name())
		if dir != t.root {
			p = t.moveIn(p)
		}
		paths = append(paths, p)
	}
	t.sweeps.Add(1)
	go func() {
		defer t.sweeps.Done()
		for _, p := range paths {
			t.queue <- p
		}
	}()
	return nil
}

// discard deletes dir asynchronously.
func (t *trashCollector) discard(dir string) {
	p := t.moveIn(dir)
	t.mu.Lock()
	if !t.closed {
		select {
		case t.queue <- p:
			t.mu.Unlock()
			return
		default:
		}
	}
	t.mu.Unlock()
	t.remove(p)
}

// moveIn renames p into the trash root and returns its new path, or p itself
// when the rename fails (it is then deleted where it is).
func (t *trashCollector) moveIn(p string) string {
	dst := filepath.Join(t.root, filepath.Base(p))
	if err := os.Rename(p, dst); err != nil {
		slog.Warn("REAPI: move action dir to trash", "dir", p, "err", err)
		return p
	}
	return dst
}

func (t *trashCollector) remove(p string) {
	if err := t.removeAll(p); err != nil {
		slog.Warn("REAPI: delete discarded action dir", "dir", p, "err", err)
	}
}

// Close stops accepting queued deletes and waits for every queued one to
// finish. A discard after Close deletes inline.
func (t *trashCollector) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.mu.Unlock()
	t.sweeps.Wait()
	close(t.queue)
	t.workers.Wait()
}
