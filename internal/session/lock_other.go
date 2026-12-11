//go:build !unix

package session

import "os"

// processAlive reports whether a process with this pid may exist. On
// Windows FindProcess fails for a pid that has no process; elsewhere it
// may always succeed, which errs on the safe side (a fork, not an
// overwrite).
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	p.Release()
	return true
}
