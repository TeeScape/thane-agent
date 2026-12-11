//go:build !unix

package agent

import "os"

// openNoBlock opens path for reading. Without O_NONBLOCK on this OS,
// readCapped relies on its type check before the open (see there).
func openNoBlock(path string) (*os.File, error) {
	return os.Open(path)
}
