//go:build !windows

package rdpdr

import (
	"os"
	"syscall"
	"time"
)

// openPort opens the parallel device without waiting for it. A device
// Go's poller can wait on stays non-blocking, so that closing the port
// stops a read or write in progress; any other waits in its system
// calls. Caller holds p.mu.
func (p *ParallelDevice) openPort() (uintptr, error) {
	fd, err := syscall.Open(p.path, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return invalidPortHandle, err
	}
	f := os.NewFile(uintptr(fd), p.path)
	if f.SetDeadline(time.Time{}) != nil {
		if err := syscall.SetNonblock(fd, false); err != nil {
			_ = f.Close() // the open already failed; its error is the one to report
			return invalidPortHandle, err
		}
	}
	p.file = f
	return uintptr(fd), nil
}
