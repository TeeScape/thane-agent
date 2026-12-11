//go:build !unix

package fstools

import "os"

// openNoBlock opens path for reading. This OS has no O_NONBLOCK open; the
// callers rely on their Lstat type check before the open.
func openNoBlock(path string) (*os.File, error) {
	return os.Open(path)
}
