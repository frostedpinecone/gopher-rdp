//go:build windows

package rdpdr

import (
	"strings"
	"syscall"
)

// portClose closes a port's handle.
func portClose(fd uintptr) error { return syscall.CloseHandle(syscall.Handle(fd)) }

// portRead reads from a port's handle.
func portRead(fd uintptr, buf []byte) (int, error) {
	var n uint32
	err := syscall.ReadFile(syscall.Handle(fd), buf, &n, nil)
	return int(n), err
}

// portWrite writes to a port's handle.
func portWrite(fd uintptr, data []byte) (int, error) {
	var n uint32
	err := syscall.WriteFile(syscall.Handle(fd), data, &n, nil)
	return int(n), err
}

// cancelPortIO asks Windows to cancel the reads and writes pending on a
// port's handle before it closes, so that a write the device no longer
// accepts ends. It is best effort: there may be nothing to cancel.
func cancelPortIO(fd uintptr) { _ = syscall.CancelIoEx(syscall.Handle(fd), nil) }

// openDevice opens a port device for reading and writing, as \\.\path
// unless the path already has that prefix.
func openDevice(path string) (syscall.Handle, error) {
	if !strings.HasPrefix(path, `\\.\`) {
		path = `\\.\` + path
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, 0, 0)
}
