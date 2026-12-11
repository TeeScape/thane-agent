//go:build unix

package agent

import (
	"os"
	"syscall"
)

// openNoBlock opens path for reading without waiting in open(2): with
// O_NONBLOCK a FIFO that has no writer opens at once (readCapped then
// rejects it as not a regular file) instead of blocking until a writer
// appears. Reads from regular files are unaffected by the flag.
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
