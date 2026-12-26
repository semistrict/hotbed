//go:build linux && (amd64 || arm64)

package profiler

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"syscall"
	"time"

	cebpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/ringbuf"
	"go.opentelemetry.io/ebpf-profiler/kallsyms"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"golang.org/x/sys/unix"
)

const (
	// commandCgroupLevel is how deep below the root a command's cgroup is in a
	// VM: /hotbed/ID (guestd.createCmdCgroup).
	commandCgroupLevel = 2
	// maxFollowed is how many commands' waits are noted at once.
	maxFollowed = 4096
	// noteRingBytes holds the notes of a tenth of a second in which 10,000
	// threads each wait. A wait that finds it full goes without a note.
	noteRingBytes = 1 << 20
	noteFrames    = 64
)

// rawNote is a waitNote as the probe writes it (takeNote).
type rawNote struct {
	Wait       uint64 // a sampledWait
	Cgroup     uint64 // the command's
	Thread     uint64 // process and thread, as bpf_get_current_pid_tgid has them
	At         uint64 // CLOCK_MONOTONIC
	Comm       [16]byte
	StackBytes int64
	Stack      [noteFrames]uint64 // innermost first
}

// noteTaker has the wait probe note the waits of the commands it follows, and
// reads the notes.
type noteTaker struct {
	*waitNotes
	resolve func(libpf.Frame) ResolvedFrame

	mu       sync.Mutex
	commands map[uint64]string // by the ID of their cgroup
	// These are nil unless the probe is loaded.
	followed *cebpf.Map // the IDs of the cgroups in commands
	ring     *ringbuf.Reader
	symbols  *kallsyms.Symbolizer
	stop     chan struct{}
}

func newNoteTaker(notes *waitNotes, resolve func(libpf.Frame) ResolvedFrame) *noteTaker {
	return &noteTaker{waitNotes: notes, resolve: resolve, commands: map[uint64]string{}}
}

// follow has the waits in the cgroup at dir noted as command id's, until unfollow
// is called.
func (t *noteTaker) follow(id, dir string) (unfollow func()) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		slog.Warn("a command's shortest-lived processes will be missing from its waits", "command", id, "err", err)
		return func() {}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.commands[st.Ino] = id
	if err := t.followLocked(st.Ino); err != nil {
		slog.Warn("a command's shortest-lived processes will be missing from its waits", "command", id, "err", err)
	}
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.readLocked()
		delete(t.commands, st.Ino)
		if t.followed != nil {
			_ = t.followed.Delete(st.Ino)
		}
	}
}

func (t *noteTaker) followLocked(cgroup uint64) error {
	if t.followed == nil {
		return nil // open does
	}
	return t.followed.Put(cgroup, uint8(1))
}

// open creates the maps the probe notes waits with, and reads them until close.
func (t *noteTaker) open(symbols *kallsyms.Symbolizer) (followed, ring *cebpf.Map, err error) {
	followed, err = cebpf.NewMap(&cebpf.MapSpec{Name: "wait_followed", Type: cebpf.Hash, KeySize: 8, ValueSize: 1, MaxEntries: maxFollowed})
	if err != nil {
		return nil, nil, fmt.Errorf("create the map of the commands whose waits are noted: %w", err)
	}
	ring, err = cebpf.NewMap(&cebpf.MapSpec{Name: "wait_notes", Type: cebpf.RingBuf, MaxEntries: noteRingBytes})
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("create the ring of noted waits: %w", err), followed.Close())
	}
	reader, err := ringbuf.NewReader(ring)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("read the ring of noted waits: %w", err), ring.Close(), followed.Close())
	}
	reader.SetDeadline(time.Unix(1, 0)) // never wait for more
	t.mu.Lock()
	defer t.mu.Unlock()
	t.followed, t.ring, t.symbols, t.stop = followed, reader, symbols, make(chan struct{})
	for cgroup, id := range t.commands {
		if err := t.followLocked(cgroup); err != nil {
			slog.Warn("a command's shortest-lived processes will be missing from its waits", "command", id, "err", err)
		}
	}
	go t.keepSettling(t.stop)
	return followed, ring, nil
}

// Close ends what open began. It does not close the maps.
func (t *noteTaker) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	close(t.stop)
	err := t.ring.Close()
	t.followed, t.ring, t.symbols, t.stop = nil, nil, nil, nil
	return err
}

func (t *noteTaker) keepSettling(stop <-chan struct{}) {
	tick := time.NewTicker(notePatience)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			t.settle("")
		}
	}
}

// settle is waitNotes.settle, of all that is noted by now.
func (t *noteTaker) settle(ended string) {
	t.read()
	t.waitNotes.settle(ended, time.Now())
}

// sampled is waitNotes.sampled, after all that is noted by now.
func (t *noteTaker) sampled(id waitID) bool {
	t.read()
	return t.waitNotes.sampled(id, time.Now())
}

func (t *noteTaker) read() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.readLocked()
}

func (t *noteTaker) readLocked() {
	if t.ring == nil {
		return
	}
	var rec ringbuf.Record
	var raw rawNote
	for {
		if err := t.ring.ReadInto(&rec); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				slog.Error("read the ring of noted waits", "err", err)
			}
			return
		}
		if _, err := binary.Decode(rec.RawSample, binary.NativeEndian, &raw); err != nil {
			slog.Error("read a noted wait", "err", err)
			continue
		}
		if id, ok := t.commands[raw.Cgroup]; ok {
			t.take(waitID{uint32(raw.Thread), sampledWait(raw.Wait)}, waitNote{t.sampleOf(&raw, id), time.Now()})
		}
	}
}

func (t *noteTaker) sampleOf(raw *rawNote, command string) Sample {
	comm, _, _ := bytes.Cut(raw.Comm[:], []byte{0})
	s := Sample{CommandID: command, Timestamp: fromMonotonic(raw.At), Comm: string(comm)}
	// Gone already, as it may well be, a process goes by its thread's name.
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", raw.Thread>>32)); err == nil {
		s.Process = programName(exe)
	}
	symbols := t.symbols.Snapshot()
	for i := min(max(raw.StackBytes, 0)/8, noteFrames) - 1; i >= 0; i-- {
		if rf := t.resolve(kernelFrame(symbols, libpf.Address(raw.Stack[i]))); rf.Name != "" {
			s.Frames = append(s.Frames, rf)
		}
	}
	return s
}

// kernelFrame is the frame at addr as ebpf-profiler makes it.
func kernelFrame(symbols kallsyms.Snapshot, addr libpf.Address) libpf.Frame {
	fr := libpf.Frame{Type: libpf.KernelFrame, AddressOrLineno: libpf.AddressOrLineno(addr - 1)}
	at, ok := symbols.ResolveAddress(addr)
	switch {
	case !ok:
	case at.Module == nil:
		fr.FunctionName = libpf.Intern(at.BPFName)
	default:
		fr.Mapping = at.Module.Mapping()
		fr.AddressOrLineno -= libpf.AddressOrLineno(at.Module.Start())
		if name, _, err := at.Module.LookupSymbolByAddress(addr); err == nil {
			fr.FunctionName = libpf.Intern(name)
		}
	}
	return fr
}

func fromMonotonic(ns uint64) time.Time {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return time.Now()
	}
	return time.Now().Add(time.Duration(int64(ns) - now.Nano()))
}

// takeNote is the part of backOnCPU that writes a rawNote of a wait to ring,
// if it is one of a followed command's. It expects the program's context in R6
// and the sampledWait in R8, uses the stack above -32, and goes on at the label
// next:
//
//	u64 cgroup = bpf_get_current_ancestor_cgroup_id(commandCgroupLevel);
//	if (!followed[cgroup])
//		goto next;
//	struct rawNote *note = bpf_ringbuf_reserve(ring, sizeof(*note), 0);
//	if (!note)
//		goto next;
//	note->Wait = R8;
//	note->Cgroup = cgroup;
//	note->Thread = bpf_get_current_pid_tgid();
//	note->At = bpf_ktime_get_ns();
//	bpf_get_current_comm(note->Comm, sizeof(note->Comm));
//	note->StackBytes = bpf_get_stack(R6, note->Stack, sizeof(note->Stack), 0);
//	bpf_ringbuf_submit(note, BPF_RB_NO_WAKEUP);
func takeNote(followed, ring *cebpf.Map, next string) asm.Instructions {
	const (
		waitOff, cgroupOff, threadOff, atOff, commOff, bytesOff, stackOff = 0, 8, 16, 24, 32, 48, 56
		noWakeup                                                          = 1
	)
	return asm.Instructions{
		asm.Mov.Imm(asm.R1, commandCgroupLevel),
		asm.FnGetCurrentAncestorCgroupId.Call(),
		asm.StoreMem(asm.RFP, -16, asm.R0, asm.DWord),
		asm.LoadMapPtr(asm.R1, followed.FD()),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -16),
		asm.FnMapLookupElem.Call(),
		asm.JEq.Imm(asm.R0, 0, next),
		asm.LoadMapPtr(asm.R1, ring.FD()),
		asm.Mov.Imm(asm.R2, stackOff+8*noteFrames),
		asm.Mov.Imm(asm.R3, 0),
		asm.FnRingbufReserve.Call(),
		asm.JEq.Imm(asm.R0, 0, next),
		asm.Mov.Reg(asm.R9, asm.R0),
		asm.StoreMem(asm.R9, waitOff, asm.R8, asm.DWord),
		asm.LoadMem(asm.R1, asm.RFP, -16, asm.DWord),
		asm.StoreMem(asm.R9, cgroupOff, asm.R1, asm.DWord),
		asm.FnGetCurrentPidTgid.Call(),
		asm.StoreMem(asm.R9, threadOff, asm.R0, asm.DWord),
		asm.FnKtimeGetNs.Call(),
		asm.StoreMem(asm.R9, atOff, asm.R0, asm.DWord),
		asm.Mov.Reg(asm.R1, asm.R9),
		asm.Add.Imm(asm.R1, commOff),
		asm.Mov.Imm(asm.R2, bytesOff-commOff),
		asm.FnGetCurrentComm.Call(),
		asm.Mov.Reg(asm.R1, asm.R6),
		asm.Mov.Reg(asm.R2, asm.R9),
		asm.Add.Imm(asm.R2, stackOff),
		asm.Mov.Imm(asm.R3, 8*noteFrames),
		asm.Mov.Imm(asm.R4, 0),
		asm.FnGetStack.Call(),
		asm.StoreMem(asm.R9, bytesOff, asm.R0, asm.DWord),
		asm.Mov.Reg(asm.R1, asm.R9),
		asm.Mov.Imm(asm.R2, noWakeup),
		asm.FnRingbufSubmit.Call(),
	}
}
