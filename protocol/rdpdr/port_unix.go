//go:build !windows

package rdpdr

import "syscall"

// portClose closes a port's file descriptor.
func portClose(fd uintptr) error { return syscall.Close(int(fd)) }

// portRead reads from a port's file descriptor.
func portRead(fd uintptr, buf []byte) (int, error) { return syscall.Read(int(fd), buf) }

// portWrite writes to a port's file descriptor.
func portWrite(fd uintptr, data []byte) (int, error) { return syscall.Write(int(fd), data) }

// openBlocking opens path with the given flags and O_NONBLOCK, so that the
// open does not wait for the device, then switches the descriptor to
// blocking reads and writes.
func openBlocking(path string, flags int) (uintptr, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NONBLOCK, 0)
	if err != nil {
		return invalidPortHandle, err
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		_ = syscall.Close(fd) // the open already failed; its error is the one to report
		return invalidPortHandle, err
	}
	return uintptr(fd), nil
}
