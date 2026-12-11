//go:build darwin || linux

package lineedit

import (
	"syscall"
	"unsafe"
)

// termState is a saved terminal configuration.
type termState struct {
	t syscall.Termios
}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

// getState reads the terminal attributes of fd. It fails when fd is not a
// terminal.
func getState(fd int) (*termState, error) {
	var s termState
	if err := ioctl(fd, ioctlGetTermios, unsafe.Pointer(&s.t)); err != nil {
		return nil, err
	}
	return &s, nil
}

// setState applies s to fd immediately, without discarding pending input.
func setState(fd int, s *termState) error {
	return ioctl(fd, ioctlSetTermios, unsafe.Pointer(&s.t))
}

// rawState derives raw mode from s, as cfmakeraw(3) does: no echo, no line
// buffering, no signals from Ctrl-C / Ctrl-Z / Ctrl-\ (they arrive as
// bytes), no CR/NL translation in either direction, 8-bit characters.
// Reads return as soon as one byte is available.
func rawState(s *termState) *termState {
	r := *s
	r.t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	r.t.Oflag &^= syscall.OPOST
	r.t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	r.t.Cflag &^= syscall.CSIZE | syscall.PARENB
	r.t.Cflag |= syscall.CS8
	r.t.Cc[syscall.VMIN] = 1
	r.t.Cc[syscall.VTIME] = 0
	return &r
}

// withTimeout returns a copy of a raw state whose reads return with no data
// after 100 ms without input (VMIN 0, VTIME 1 decisecond).
func withTimeout(s *termState) *termState {
	r := *s
	r.t.Cc[syscall.VMIN] = 0
	r.t.Cc[syscall.VTIME] = 1
	return &r
}

// termWidth returns the terminal's width in columns, or 0 if unknown.
func termWidth(fd int) int {
	var ws struct{ Row, Col, Xpixel, Ypixel uint16 }
	if err := ioctl(fd, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)); err != nil {
		return 0
	}
	return int(ws.Col)
}

// readFD reads from fd, retrying when a signal interrupts the call.
func readFD(fd int, p []byte) (int, error) {
	for {
		n, err := syscall.Read(fd, p)
		if err == syscall.EINTR {
			continue
		}
		if n < 0 {
			n = 0
		}
		return n, err
	}
}
