//go:build darwin || linux

package lineedit

import (
	"os"
	"syscall"
	"testing"
)

// TestRawModeRoundTrip toggles raw mode on the controlling terminal, when
// there is one, and checks the original state comes back.
func TestRawModeRoundTrip(t *testing.T) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no controlling terminal")
	}
	defer tty.Close()
	fd := int(tty.Fd())
	old, err := getState(fd)
	if err != nil {
		t.Skip("not a terminal:", err)
	}
	defer setState(fd, old)
	if err := setState(fd, rawState(old)); err != nil {
		t.Fatal(err)
	}
	now, err := getState(fd)
	if err != nil {
		t.Fatal(err)
	}
	if now.t.Lflag&(syscall.ICANON|syscall.ECHO|syscall.ISIG) != 0 {
		t.Error("raw mode still has ICANON/ECHO/ISIG")
	}
	if err := setState(fd, old); err != nil {
		t.Fatal(err)
	}
	back, _ := getState(fd)
	// PENDIN is state the driver sets itself when input is pending as
	// canonical mode comes back; it is not part of what was saved.
	back.t.Lflag &^= syscall.PENDIN
	old.t.Lflag &^= syscall.PENDIN
	if back.t != old.t {
		t.Errorf("terminal state not restored:\n got  %+v\n want %+v", back.t, old.t)
	}
	if termWidth(fd) <= 0 {
		t.Log("terminal reports no width")
	}
}
