//go:build linux

package lineedit

import "syscall"

// ioctl requests that read and write the terminal attributes (termios).
const (
	ioctlGetTermios = syscall.TCGETS
	ioctlSetTermios = syscall.TCSETS
)
