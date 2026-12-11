//go:build unix

package claudecli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TeeScape/thane-agent/internal/llm"
)

// Cancellation must return promptly and kill claude's whole process group,
// including a child that also holds the output pipe open.
func TestStreamCancelKillsProcessGroup(t *testing.T) {
	f := newFake(t, []string{initLine, statusLine}, `sleep 60 &
echo $! > "$d/childpid"
sleep 60`)
	p := f.provider(t, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := p.Stream(ctx, llm.Request{Messages: []llm.Message{llm.UserText("q")}}, nil)
		done <- err
	}()
	pidFile := filepath.Join(f.dir, "childpid")
	var pid int
	for deadline := time.Now().Add(10 * time.Second); ; {
		if b, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("fake claude did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("Stream returned %v after cancel", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stream did not return after cancel")
	}
	if pid <= 0 {
		t.Fatal("no child pid")
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("child of claude survived cancellation")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
