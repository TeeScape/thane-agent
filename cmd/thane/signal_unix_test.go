//go:build unix

package main

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

// C3: Ctrl-\ (SIGQUIT) shuts thane down like SIGTERM: the context is
// cancelled (which kills a running command's process group) and the
// clean-ups run (the terminal is restored), instead of the Go runtime
// exiting at once with a goroutine dump.
func TestTerminatorHandlesSIGQUIT(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	term := newTerminator(cancel)
	defer term.stop() // well before the grace period, or the loop would os.Exit
	cleaned := make(chan struct{})
	term.onSignal(func() { close(cleaned) })

	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan struct{}{ctx.Done(), cleaned} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("SIGQUIT did not cancel the context and run the clean-ups")
		}
	}
	if got := term.signal(); got != int(syscall.SIGQUIT) {
		t.Errorf("signal %d, want %d (exit code 128+%d)", got, syscall.SIGQUIT, syscall.SIGQUIT)
	}
}
