//go:build unix

package claudecli

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup starts claude as the leader of its own process group and
// makes cancellation kill the whole group, so no child of claude outlives
// the call.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// Cancel only runs before Wait has reaped claude, so the group id
		// (claude's pid) cannot have been reused yet.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
