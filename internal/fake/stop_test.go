package fake

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/unit"
)

// escapeHelperEnv makes the test binary, run by a unit, the process of
// TestStopClosesOutputHeldOutsideTheGroup that leaves the unit's group.
const escapeHelperEnv = "HOTBED_FAKE_TEST_ESCAPE"

func TestMain(m *testing.M) {
	if os.Getenv(escapeHelperEnv) != "" {
		escapeAndHold()
	}
	os.Exit(m.Run())
}

// escapeAndHold leaves its process group, says so on the stdout it keeps
// open, and blocks till killed.
func escapeAndHold() {
	if err := syscall.Setpgid(0, 0); err != nil {
		fmt.Println("setpgid:", err)
		os.Exit(1)
	}
	fmt.Printf("escaped %d\n", os.Getpid())
	for { // not select{}: the runtime ends a program with nothing left to wake it
		time.Sleep(time.Hour)
	}
}

// stopWithin stops unit name, failing the test if Stop has not returned in
// d: a hang, not slowness, is what it catches.
func stopWithin(t *testing.T, u *Units, name string, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- u.Stop(t.Context(), name) }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("Stop(%s) hung past %v", name, d)
		return nil
	}
}

// awaitLog waits for the unit's log to match re and returns its first
// submatch.
func awaitLog(t *testing.T, log string, re *regexp.Regexp) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(log)
		if m := re.FindSubmatch(b); m != nil {
			return string(m[1])
		}
		if time.Now().After(deadline) {
			t.Fatalf("log %s never matched %v; it has %q", log, re, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// gone waits for pid to be gone (a killed orphan is reaped by init) and
// reports whether it went.
func gone(pid int) bool {
	deadline := time.Now().Add(10 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func killPID(t *testing.T, pid int) {
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
}

// A unit whose process exited, leaving a child holding its output blocked
// for good, is stopped: Stop kills the child and returns (issue 52). Once
// the unit's process was reaped, its group was out of Stop's reach, and
// Stop waited on the output forever.
func TestStopKillsWhatTheUnitLeftHoldingItsOutput(t *testing.T) {
	u := &Units{}
	t.Cleanup(u.Close)
	dir := t.TempDir()
	log := filepath.Join(dir, "out.log")
	// The child blocks opening a fifo no one writes.
	if err := u.Start(t.Context(), unit.Spec{
		Name: "hotbed-left", RootDir: dir, Dir: dir, Log: log,
		Argv: []string{"/bin/sh", "-c", `mkfifo hold && { /bin/sh -c 'echo "holding $$"; exec cat hold' & } && echo "leader $$"`},
	}); err != nil {
		t.Fatal(err)
	}
	leader := awaitLog(t, log, regexp.MustCompile(`leader (\d+)`))
	child, _ := strconv.Atoi(awaitLog(t, log, regexp.MustCompile(`holding (\d+)`)))
	killPID(t, child)
	// The child is an orphan once the unit's process has exited.
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(child)).Output()
		if err != nil {
			t.Fatalf("ps of the child %d: %v", child, err)
		}
		if strings.TrimSpace(string(out)) != leader {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unit's process %s never exited", leader)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := stopWithin(t, u, "hotbed-left", 20*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !gone(child) {
		t.Fatalf("the unit's child %d outlived Stop", child)
	}
}

// Stop kills every process of a unit that forks without pause, even one
// forked as the kill goes out, which macOS's killpg misses (issue 52): it
// would hold the unit's output open and Stop would never return.
func TestStopKillsAForkingUnit(t *testing.T) {
	u := &Units{}
	t.Cleanup(u.Close)
	dir := t.TempDir()
	for i := range 10 {
		name := fmt.Sprintf("hotbed-forking-%d", i)
		log := filepath.Join(dir, name+".log")
		fifo := filepath.Join(dir, fmt.Sprintf("hold-%d", i))
		// Each child blocks opening a fifo no one writes.
		if err := u.Start(t.Context(), unit.Spec{
			Name: name, RootDir: dir, Dir: dir, Log: log,
			Argv: []string{"/bin/sh", "-c", `mkfifo "$1" && echo forking && while :; do /bin/sh -c 'exec cat "$1"' sh "$1" & done`, "sh", fifo},
		}); err != nil {
			t.Fatal(err)
		}
		awaitLog(t, log, regexp.MustCompile(`(forking)`))
		if err := stopWithin(t, u, name, 20*time.Second); err != nil {
			t.Fatalf("Stop(%s): %v", name, err)
		}
	}
}

// A process that left a unit's process group still holding its output
// does not hang Stop: the unit's group killed, Stop closes the output,
// ends the unit, and says why.
func TestStopClosesOutputHeldOutsideTheGroup(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	u := &Units{}
	t.Cleanup(u.Close)
	dir := t.TempDir()
	log := filepath.Join(dir, "out.log")
	if err := u.Start(t.Context(), unit.Spec{
		Name: "hotbed-escaped", RootDir: dir, Dir: dir, Log: log,
		Env:  []string{escapeHelperEnv + "=1"},
		Argv: []string{"/bin/sh", "-c", `"$1" & wait`, "sh", exe},
	}); err != nil {
		t.Fatal(err)
	}
	escaped, _ := strconv.Atoi(awaitLog(t, log, regexp.MustCompile(`escaped (\d+)`)))
	killPID(t, escaped)
	err = stopWithin(t, u, "hotbed-escaped", outputGrace+20*time.Second)
	if err == nil || !strings.Contains(err.Error(), "a process outside its process group still held its output") {
		t.Fatalf("Stop = %v, want it to say a process outside the group held the output", err)
	}
	if st, _ := u.Status(t.Context(), "hotbed-escaped"); st.Loaded {
		t.Fatalf("unit after Stop: %+v, want it forgotten", st)
	}
}
