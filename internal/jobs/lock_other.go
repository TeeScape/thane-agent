//go:build !unix

package jobs

import "os"

// lockDir is a no-op where flock is not available.
func lockDir(dir string) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return func() {}, nil
}
