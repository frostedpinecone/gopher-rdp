package urbdrc

import (
	"errors"
	"strings"
	"syscall"
	"testing"
)

// TestDetachKernelDriverErrors uses an invalid descriptor so no USB
// hardware is involved. Both interfaces should still be attempted.
func TestDetachKernelDriverErrors(t *testing.T) {
	dev := LinuxUSBDevice{fd: -1, numIfaces: 2}
	err := dev.DetachKernelDriver()
	if !errors.Is(err, syscall.EBADF) {
		t.Fatalf("detach error = %v, want bad file descriptor", err)
	}
	for _, iface := range []string{"interface 0", "interface 1"} {
		if !strings.Contains(err.Error(), iface) {
			t.Errorf("missing failure for %s in %v", iface, err)
		}
	}
}
