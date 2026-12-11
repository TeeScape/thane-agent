//go:build unix

package session

import (
	"errors"
	"syscall"
)

// processAlive reports whether a process with this pid exists. Signal 0
// only checks; EPERM means it exists but belongs to another user.
func processAlive(pid int) bool {
	if pid <= 0 { // kill(0) and kill(-n) address process groups
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
