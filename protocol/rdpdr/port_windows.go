//go:build windows

package rdpdr

import (
	"os"
	"strings"
	"syscall"
	"time"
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

// cancelPortIO cancels pending I/O and waits for the reader. A read
// already taken off the queue can enter ReadFile just after CancelIoEx,
// so repeat the cancellation until the worker has retired.
func cancelPortIO(fd uintptr, _ *os.File, done <-chan struct{}) {
	for {
		_ = syscall.CancelIoEx(syscall.Handle(fd), nil)
		if done == nil {
			return
		}
		select {
		case <-done:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// openDevice opens a port device for reading and writing, as \\.\path
// unless the path already has that prefix.
func openDevice(path string, flags uint32) (syscall.Handle, error) {
	if !strings.HasPrefix(path, `\\.\`) {
		path = `\\.\` + path
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_EXISTING, flags, 0)
}
