//go:build linux

package rdpdr

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// Terminal settings requests used by the port's flow control.
const (
	getFlowTermios = unix.TCGETS
	setFlowTermios = unix.TCSETS
)

// tiocInQ reports the number of bytes waiting for a read.
const tiocInQ = syscall.TIOCINQ

// cbaud is CBAUD, the speed bits of c_cflag, from asm-generic/termbits.h,
// which x86, ARM and RISC-V use; the syscall package does not define it.
const cbaud = 0x100F

// setTermiosSpeed sets t's speed in the CBAUD bits of c_cflag, where
// TCSETS reads it. Termios's Ispeed and Ospeed follow glibc's struct
// termios and never reach the kernel through TCSETS.
func setTermiosSpeed(t *syscall.Termios, speed uint32) {
	t.Cflag = t.Cflag&^cbaud | speed&cbaud
}

// getTermiosSpeed returns t's speed from the CBAUD bits of c_cflag.
func getTermiosSpeed(t *syscall.Termios) uint32 {
	return t.Cflag & cbaud
}
