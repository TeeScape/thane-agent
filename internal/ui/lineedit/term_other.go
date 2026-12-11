//go:build !darwin && !linux

package lineedit

import "errors"

// On other systems thane never enters raw mode: IsTerminal reports false and
// the editor falls back to plain line reading.

type termState struct{}

var errUnsupported = errors.New("lineedit: terminal control is not supported on this system")

func getState(fd int) (*termState, error)  { return nil, errUnsupported }
func setState(fd int, s *termState) error  { return errUnsupported }
func rawState(s *termState) *termState     { return s }
func withTimeout(s *termState) *termState  { return s }
func termWidth(fd int) int                 { return 0 }
func readFD(fd int, p []byte) (int, error) { return 0, errUnsupported }
