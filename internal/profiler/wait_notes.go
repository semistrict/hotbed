package profiler

import (
	"sync"
	"time"
)

const (
	// notePatience is how long a note waits for ebpf-profiler's sample of the
	// same wait, which reads those four times a second.
	notePatience = time.Second
	// toldFor is how long a recorded wait is remembered, for its other account
	// not to count it again.
	toldFor = 10 * time.Second
)

// waitID names a sampled wait: no thread waits twice for the same nanoseconds
// in toldFor.
type waitID struct {
	thread uint32
	wait   sampledWait
}

// waitNote is the wait probe's own account of a wait: whose it was, and the
// kernel's part of the stack.
type waitNote struct {
	sample Sample
	taken  time.Time
}

// waitNotes makes one of the two accounts there are of each wait in a command.
// ebpf-profiler's has the whole stack, but it gives none for a process it has
// yet to look up, so none for one that waits but once, and is late with that of
// the last wait before a command ends, whose profile is read then. The note is
// there from the start, and counts if the other does not come.
type waitNotes struct {
	record func(Sample, sampledWait)

	mu   sync.Mutex
	open map[waitID]waitNote  // not recorded yet
	told map[waitID]time.Time // recorded, by either account
}

func newWaitNotes(record func(Sample, sampledWait)) *waitNotes {
	return &waitNotes{record: record, open: map[waitID]waitNote{}, told: map[waitID]time.Time{}}
}

func (n *waitNotes) take(id waitID, note waitNote) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.told[id]; !ok {
		n.open[id] = note
	}
}

// sampled says that ebpf-profiler has sampled wait id, and reports whether that
// is to be recorded: not if its note was.
func (n *waitNotes) sampled(id waitID, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.open, id)
	if _, ok := n.told[id]; ok {
		return false
	}
	n.told[id] = now
	return true
}

// settle records the notes that have waited long enough for the other account,
// and all those of command ended, "" for none.
func (n *waitNotes) settle(ended string, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, note := range n.open {
		if now.Sub(note.taken) < notePatience && (ended == "" || note.sample.CommandID != ended) {
			continue
		}
		delete(n.open, id)
		n.told[id] = now
		n.record(note.sample, id.wait)
	}
	for id, at := range n.told {
		if now.Sub(at) > toldFor {
			delete(n.told, id)
		}
	}
}
