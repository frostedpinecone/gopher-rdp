//go:build darwin

package rdpdr

import (
	"math"
	"syscall"

	"golang.org/x/sys/unix"
)

// Terminal settings requests used by the port's flow control.
const (
	getFlowTermios = unix.TIOCGETA
	setFlowTermios = unix.TIOCSETA
)

// tiocInQ is FIONREAD, _IOR('f', 127, int) in Darwin's sys/filio.h.
const tiocInQ = 0x4004667f

// setTermiosSpeed sets t's input and output speeds.
func setTermiosSpeed(t *syscall.Termios, speed uint32) {
	t.Ispeed = uint64(speed)
	t.Ospeed = uint64(speed)
}

// getTermiosSpeed returns t's input speed.
func getTermiosSpeed(t *syscall.Termios) uint32 {
	return uint32(t.Ispeed & math.MaxUint32)
}
