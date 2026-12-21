//go:build !windows

package rdpdr

import "syscall"

// portClose closes a port's file descriptor.
func portClose(fd uintptr) error { return syscall.Close(int(fd)) }

// portRead reads from a port's file descriptor.
func portRead(fd uintptr, buf []byte) (int, error) { return syscall.Read(int(fd), buf) }

// portWrite writes to a port's file descriptor.
func portWrite(fd uintptr, data []byte) (int, error) { return syscall.Write(int(fd), data) }

// cancelPortIO does nothing: closing a port's file stops the reads and
// writes waiting in Go's poller.
func cancelPortIO(uintptr) {}
