//go:build !windows

package rdpdr

import (
	"os"
	"syscall"
	"time"
)

// openPort keeps the descriptor non-blocking even when Go cannot poll
// it. In that case transfer waits between attempts. Caller holds p.mu.
func (p *ParallelDevice) openPort() (uintptr, error) {
	fd, err := syscall.Open(p.path, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return invalidPortHandle, err
	}
	f := os.NewFile(uintptr(fd), p.path)
	if f.SetDeadline(time.Time{}) != nil {
		p.stopRetry = make(chan struct{})
	}
	p.file = f
	return uintptr(fd), nil
}
