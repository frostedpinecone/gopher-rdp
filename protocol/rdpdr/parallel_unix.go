//go:build !windows

package rdpdr

import "syscall"

// openPort opens the parallel device. Caller holds p.mu.
func (p *ParallelDevice) openPort() (uintptr, error) {
	return openBlocking(p.path, syscall.O_RDWR)
}
