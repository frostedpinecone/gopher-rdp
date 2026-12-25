//go:build !windows

package rdpdr

import (
	"os"
	"syscall"
)

// portClose closes a port's file descriptor.
func portClose(fd uintptr) error { return syscall.Close(int(fd)) }

// portRead reads from a port's file descriptor.
func portRead(fd uintptr, buf []byte) (int, error) { return syscall.Read(int(fd), buf) }

// portWrite writes to a port's file descriptor.
func portWrite(fd uintptr, data []byte) (int, error) { return syscall.Write(int(fd), data) }

// cancelPortIO wakes a read in Go's poller before releasing the file.
// A port without deadline support has already stopped its retry loop.
func cancelPortIO(_ uintptr, file *os.File, done <-chan struct{}) {
	if done != nil {
		_ = file.SetReadDeadline(aborted)
		<-done
	}
}
