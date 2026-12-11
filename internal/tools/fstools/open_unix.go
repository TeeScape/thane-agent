//go:build unix

package fstools

import (
	"os"
	"syscall"
)

// openNoBlock opens path for reading without waiting in open(2). The
// callers check the file type with Lstat first, but the file can be
// replaced in between; with O_NONBLOCK a FIFO that has no writer then opens
// at once (and is refused by the caller's check of the opened file) instead
// of blocking the tool, and the agent with it, until a writer appears.
// Reads from regular files and directories are unaffected by the flag.
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
