// Package kept keeps all that a command inside a run wrote, however little of
// it the run's script lets through: a run of several commands, each piped
// through a filter of its own, then loses nothing.
//
// hotbed-keep, on the PATH of every workspace, runs a command (or reads a
// pipe) and passes its output on as it is, sending a copy to the run's
// worker, which writes it to a kept log beside the run's own output.
package kept

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/semistrict/hotbed/internal/cmdprogress"
	"github.com/semistrict/hotbed/internal/shell"
)

// Name is the program's: the hotbed and hotbed-guestd binaries are it when
// run by this name.
const Name = "hotbed-keep"

const usage = `Usage: hotbed-keep COMMAND [ARG...]
       ... | hotbed-keep

Keep everything a command writes, whatever its pipe lets through:

  hotbed-keep make test 2>&1 | grep FAIL
  for t in a b; do ./$t.sh; done 2>&1 | hotbed-keep | tail -5

It changes nothing else: the same output goes down the pipe, and COMMAND's exit
status is its own. Errors are kept with 2>&1; without it they go where they
went, to the run's own output. Read what was kept, during the run or after:

  hotbed output RUN --kept 1      the first command kept (--grep, --tail, ...)
  hotbed output RUN --kept all    all of them, each line marked with its number

COMMAND is a program: for a shell function, a builtin or a loop, use the pipe.
With sudo, hotbed-keep goes first: hotbed-keep sudo COMMAND.
`

// How hotbed-keep exits when COMMAND did not run, as a shell and env do.
const (
	exitCannot     = 125
	exitCannotExec = 126
	exitNotFound   = 127
	exitSignal     = 128 // and the signal's number
)

// startWait is how long a command waits to start for a worker that does not
// answer: one restarting is back well within it.
const startWait = time.Minute

// ExitIfInvoked runs hotbed-keep, and exits, when the program was run by that
// name. Otherwise it returns.
func ExitIfInvoked() {
	if len(os.Args) > 0 && filepath.Base(os.Args[0]) == Name {
		os.Exit(run(os.Args[1:]))
	}
}

func say(format string, args ...any) {
	fmt.Fprintf(os.Stderr, Name+": "+format+"\n", args...)
}

func run(args []string) int {
	if len(args) > 0 {
		switch {
		case args[0] == "-h" || args[0] == "--help":
			fmt.Print(usage)
			return 0
		case args[0] == "--":
			args = args[1:]
		case strings.HasPrefix(args[0], "-"):
			say("unknown flag %s: it takes a command, or a pipe to read\n%s", args[0], usage)
			return exitCannot
		}
	}
	if len(args) == 0 && term.IsTerminal(int(os.Stdin.Fd())) {
		say("no command given, and no pipe to read\n%s", usage)
		return exitCannot
	}
	if len(args) > 0 && term.IsTerminal(int(os.Stdout.Fd())) {
		// No pipe takes any of it: the run's own output has it all, and the
		// command its terminal.
		return replace(args)
	}
	endpoint := os.Getenv(cmdprogress.EnvVar)
	if endpoint == "" {
		say("%s is not set, so there is no run to keep output for: only a command hotbed runs has it (hotbed run), and sudo, env -i and containers drop it", cmdprogress.EnvVar)
		return exitCannot
	}
	label := "(a pipe)"
	if len(args) > 0 {
		label = shell.Join(args)
	}
	rec, err := record(endpoint, label, startWait, giveUp, say)
	if err != nil {
		say("cannot keep output, so it did not run: %v", err)
		return exitCannot
	}
	// A pipe closed downstream is met where it is written to; the command
	// itself still gets its signal.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	if len(args) == 0 {
		// What stops the script's processes lets this one read the last words
		// of the command it is for.
		leaveGroup()
		pass(os.Stdin, rec, sameFile(os.Stdout, os.Stderr))
		finish(rec, nil)
		return 0
	}
	code := runKept(args, rec)
	finish(rec, &code)
	return code
}

func finish(rec *recorder, code *int) {
	if err := rec.finish(code); err != nil {
		say("some of the output was not kept: %v", err)
	}
}

// pass copies from to stdout and to rec until it ends, or until stdout is
// closed. Whichever end closes, the other is let go of too, so who is there
// learns so as it would have without hotbed-keep between them. errs says that
// what from carries is stderr as well.
func pass(from *os.File, rec *recorder, errs bool) {
	defer func() {
		letGo(os.Stdout)
		if errs {
			letGo(os.Stderr)
		}
	}()
	defer from.Close()
	buf := make([]byte, 64<<10)
	for {
		n, err := from.Read(buf)
		if n > 0 {
			// Kept first: what comes after the pipe may stop everything. That
			// the worker did not take it, finish says.
			_, _ = rec.Write(buf[:n])
			if _, werr := os.Stdout.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// letGo closes f, one of hotbed-keep's own, if it is a pipe: who is at its
// other end may be waiting for that, with the command still to run on, or
// some of its output still to be sent.
func letGo(f *os.File) {
	if st, err := f.Stat(); err != nil || st.Mode()&(fs.ModeNamedPipe|fs.ModeSocket) == 0 {
		return
	}
	// Not left closed: whatever is opened next would be f.
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer null.Close()
	_ = unix.Dup2(int(null.Fd()), int(f.Fd()))
}

// runKept runs args, its output passed on and kept, and returns its exit
// status as a shell has it. Like the pipe it stands in, it waits until
// nothing holds the output any more.
func runKept(args []string, rec *recorder) int {
	path, code, err := look(args[0])
	if err != nil {
		// Kept as well: its stderr may be going into a filter.
		fmt.Fprintf(rec, "%s: %v\n", Name, err)
		say("%v", err)
		return code
	}
	out, w, err := os.Pipe()
	if err != nil {
		say("%v", err)
		return exitCannot
	}
	cmd := &exec.Cmd{Path: path, Args: args, Stdin: os.Stdin, Stdout: w, Stderr: os.Stderr}
	errs := sameFile(os.Stdout, os.Stderr)
	if errs {
		cmd.Stderr = w // 2>&1: one pipe, so the order stays
	}
	signals, ignored := catchSignals()
	err = cmd.Start()
	if errors.Is(err, syscall.ENOEXEC) {
		// A script with no #! line, which a shell runs itself.
		cmd = &exec.Cmd{Path: "/bin/sh", Args: append([]string{"sh", path}, args[1:]...), Stdin: cmd.Stdin, Stdout: cmd.Stdout, Stderr: cmd.Stderr}
		err = cmd.Start()
	}
	w.Close()
	if err != nil {
		out.Close()
		err = fmt.Errorf("%s: %w", args[0], errors.Unwrap(err))
		fmt.Fprintf(rec, "%s: %v\n", Name, err)
		say("%v", err)
		return exitCannotExec
	}
	if len(ignored) > 0 {
		// Only now: the command is to start ignoring them too, as its script
		// has it (in the background, an interrupt), but may choose not to.
		signal.Notify(signals, ignored...)
	}
	letGo(os.Stdin)
	go passSignals(signals, cmd.Process, leaveGroup())
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		pass(out, rec, errs)
	}()
	_ = cmd.Wait()
	// One that comes from here on ends hotbed-keep, waiting for what the
	// command left behind.
	signal.Stop(signals)
	close(signals)
	<-passed
	return exitCode(cmd.ProcessState)
}

func exitCode(st *os.ProcessState) int {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return exitSignal + int(ws.Signal())
	}
	return st.ExitCode()
}

// look finds the program name runs, as a shell does.
func look(name string) (path string, code int, err error) {
	path, err = exec.LookPath(name)
	switch {
	case err == nil || errors.Is(err, exec.ErrDot):
		return path, 0, nil
	case errors.Is(err, fs.ErrPermission):
		return "", exitCannotExec, fmt.Errorf("%s: permission denied", name)
	case strings.Contains(name, "=") && !strings.Contains(name, "/"):
		return "", exitNotFound, fmt.Errorf("%s: command not found; to set a variable for the command: %s %s COMMAND", name, name, Name)
	}
	return "", exitNotFound, fmt.Errorf("%s: command not found; for a shell function or builtin, use the pipe: %s 2>&1 | %s", name, name, Name)
}

// replace becomes args.
func replace(args []string) int {
	path, code, err := look(args[0])
	if err != nil {
		say("%v", err)
		return code
	}
	say("%s: %v", args[0], syscall.Exec(path, args, os.Environ()))
	return exitCannotExec
}

func sameFile(a, b *os.File) bool {
	as, aerr := a.Stat()
	bs, berr := b.Stat()
	return aerr == nil && berr == nil && os.SameFile(as, bs)
}

// catchSignals takes the signals sent to hotbed-keep in the command's stead,
// until what it returns is stopped and closed, but for those ignored so far.
func catchSignals() (got chan os.Signal, ignored []os.Signal) {
	got = make(chan os.Signal, 8)
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGQUIT} {
		if signal.Ignored(sig) {
			ignored = append(ignored, sig)
		} else {
			signal.Notify(got, sig)
		}
	}
	return got, ignored
}

// hasTerminal says whether hotbed-keep's script runs in a terminal.
func hasTerminal() bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	tty.Close()
	return true
}

// leaveGroup takes hotbed-keep, and not the command it started, out of the
// process group its script gave them, and says whether it did. A signal for
// the group (hotbed stop, timeout, a terminal's interrupt) then reaches the
// command once, as it would have alone, and one that does reach hotbed-keep
// was meant for the command, and is passed on. It stays in a group that is not
// its session's first in a terminal, though: that is a job of a shell someone
// types in, which stops and goes on as one.
func leaveGroup() bool {
	if sid, err := unix.Getsid(0); err != nil || sid != unix.Getpgrp() && hasTerminal() {
		return false
	}
	return unix.Setpgid(0, 0) == nil // which the group's leader cannot
}

// passSignals passes on to p what comes. left says that hotbed-keep is out of
// p's group; else a terminal's interrupts, which go to the whole group, have
// reached p already.
func passSignals(got <-chan os.Signal, p *os.Process, left bool) {
	had := !left && hasTerminal()
	for sig := range got {
		if !had || sig != syscall.SIGINT && sig != syscall.SIGQUIT {
			_ = p.Signal(sig)
		}
	}
}
