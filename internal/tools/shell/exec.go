package shell

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Timing of process clean-up.
const (
	killGrace  = 2 * time.Second        // SIGTERM, then SIGKILL after this
	strayGrace = 2 * time.Second        // shell exited, output still held open
	drainWait  = 500 * time.Millisecond // after killing, wait this long for the output to close
)

// Output kept for the model: the first headSize and the last tailSize
// bytes. Together with the status lines this stays within tools.MaxOutput.
const (
	headSize = 13000
	tailSize = 15000
)

// extraEnv is added to the inherited environment: never prompt for git
// credentials, never start a pager, and let scripts know they run under thane.
var extraEnv = []string{"GIT_TERMINAL_PROMPT=0", "PAGER=cat", "GIT_PAGER=cat", "THANE=1"}

// outcome is what happened to one command.
type outcome struct {
	output    string // combined stdout+stderr, capped
	exitCode  int    // valid when signal == "" and neither timedOut nor cancelled
	signal    string // set when the shell died from a signal thane did not send
	timedOut  bool
	cancelled bool
	stray     bool // background processes holding the output were killed after the shell exited
}

// shellPath prefers bash and falls back to POSIX sh.
func shellPath() string {
	if st, err := os.Stat("/bin/bash"); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
		return "/bin/bash"
	}
	return "/bin/sh"
}

// execute runs command with `<shell> -c` in dir and waits for it, the
// timeout or ctx, whichever comes first. The error is non-nil only when the
// command could not be started.
func execute(ctx context.Context, dir, command string, timeout time.Duration) (outcome, error) {
	var o outcome
	if ctx.Err() != nil { // cancelled before it started: do not start it
		o.cancelled = true
		return o, nil
	}

	// One pipe for both stdout and stderr keeps their output in order.
	pr, pw, err := os.Pipe()
	if err != nil {
		return o, err
	}
	defer pr.Close()

	cmd := exec.Command(shellPath(), "-c", "--", command)
	cmd.Dir = dir
	// Later entries win over inherited ones. PWD must match Dir (os/exec
	// only sets it itself when Env is nil).
	cmd.Env = append(append(os.Environ(), extraEnv...), "PWD="+dir)
	// cmd.Stdin stays nil: os/exec connects it to /dev/null.
	cmd.Stdout = pw
	cmd.Stderr = pw
	// A new session puts the command in its own process group (pgid = pid),
	// so the whole tree can be signalled at once, and detaches it from thane's
	// controlling terminal: it cannot read the user's keystrokes or write to
	// the screen behind thane's back via /dev/tty, and password prompts fail
	// immediately instead of hanging.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	err = cmd.Start()
	pw.Close() // the child has its own copy; ours must go so that EOF can arrive
	if err != nil {
		return o, err
	}
	pgid := cmd.Process.Pid

	capture := newCapture(headSize, tailSize)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := pr.Read(buf)
			capture.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}()

	var state *os.ProcessState
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_ = cmd.Wait() // the exit status is read from cmd.ProcessState below
		state = cmd.ProcessState
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-waitDone:
		// The shell exited. Background jobs it started may still hold the
		// output pipe: give them a moment, then stop them.
		grace := time.NewTimer(strayGrace)
		defer grace.Stop()
		select {
		case <-readDone:
		case <-grace.C:
			o.stray = true
			killGroup(pgid)
		case <-timer.C:
			o.timedOut = true
			killGroup(pgid)
		case <-ctx.Done():
			o.cancelled = true
			killGroup(pgid)
		}
	case <-timer.C:
		o.timedOut = true
		killGroup(pgid)
	case <-ctx.Done():
		o.cancelled = true
		killGroup(pgid)
	}
	<-waitDone

	// Anything still holding the pipe now has left our process group (it
	// started its own session). Stop reading rather than wait for it.
	select {
	case <-readDone:
	case <-time.After(drainWait):
		pr.Close() // unblocks the reader
		<-readDone
	}

	o.output = capture.String()
	if state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			o.signal = ws.Signal().String()
		}
		o.exitCode = state.ExitCode()
	}
	return o, nil
}

// killGroup stops every process in the group: SIGTERM first so programs
// can clean up, then SIGKILL for whatever is left after killGrace.
func killGroup(pgid int) {
	// kill(-1) would signal every process we may signal, and kill(0) our
	// own group: never do either.
	if pgid <= 1 {
		return
	}
	if err := syscall.Kill(-pgid, syscall.SIGTERM); errors.Is(err, syscall.ESRCH) {
		return // the group is already gone
	}
	deadline := time.Now().Add(killGrace)
	for time.Now().Before(deadline) {
		// Signal 0 only checks whether any process in the group is left.
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}
