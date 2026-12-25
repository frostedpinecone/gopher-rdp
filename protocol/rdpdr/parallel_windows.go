//go:build windows

package rdpdr

// openPort opens the parallel device. Caller holds p.mu.
func (p *ParallelDevice) openPort() (uintptr, error) {
	handle, err := openDevice(p.path, 0)
	if err != nil {
		return invalidPortHandle, err
	}
	return uintptr(handle), nil
}
