//go:build darwin

package rdpdr

import (
	"math"
	"syscall"
)

// setTermiosSpeed sets t's input and output speeds.
func setTermiosSpeed(t *syscall.Termios, speed uint32) {
	t.Ispeed = uint64(speed)
	t.Ospeed = uint64(speed)
}

// getTermiosSpeed returns t's input speed.
func getTermiosSpeed(t *syscall.Termios) uint32 {
	return uint32(t.Ispeed & math.MaxUint32)
}
