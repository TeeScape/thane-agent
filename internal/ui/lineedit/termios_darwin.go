//go:build darwin

package lineedit

import "syscall"

// ioctl requests that read and write the terminal attributes (termios).
const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
)
