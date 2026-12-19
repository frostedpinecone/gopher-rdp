//go:build linux

package rdpdr

import (
	"syscall"
	"testing"
)

// TestTermiosSpeed checks that a speed goes into the CBAUD bits of
// c_cflag, CBAUDEX included, replacing the old speed and keeping the
// other bits.
func TestTermiosSpeed(t *testing.T) {
	var tio syscall.Termios
	tio.Cflag = syscall.CS8 | syscall.CREAD | b460800
	setTermiosSpeed(&tio, b9600)
	if tio.Cflag != syscall.CS8|syscall.CREAD|0x0D || getTermiosSpeed(&tio) != b9600 {
		t.Errorf("9600: c_cflag %#x", tio.Cflag)
	}
	setTermiosSpeed(&tio, b115200)
	if tio.Cflag != syscall.CS8|syscall.CREAD|0x1002 || getTermiosSpeed(&tio) != b115200 {
		t.Errorf("115200: c_cflag %#x", tio.Cflag)
	}
}
