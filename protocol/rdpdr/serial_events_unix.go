//go:build !windows

package rdpdr

import (
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// receiveMonitor tracks the input already reported or present before
// SET_WAIT_MASK. A read can take new input before WAIT_ON_MASK or before
// the poller wakes. In that case received remembers the event. Guarded
// by the port's mu, including each nonblocking read of the terminal.
type receiveMonitor struct {
	file     *os.File
	poll     syscall.RawConn
	queued   int
	received bool
}

// newReceiveEvents uses a separate poll descriptor so a wait and a read
// can block independently and never change each other's deadlines.
// Caller holds s.mu while establishing the initial queue size.
func (s *SerialDevice) newReceiveEvents(enable bool) (*receiveEvents, uint32) {
	if !enable {
		return nil, StatusSuccess
	}
	fd, err := unix.FcntlInt(s.fd, unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, StatusUnsuccessful
	}
	file := os.NewFile(uintptr(fd), s.path)
	poll, err := file.SyscallConn()
	if err != nil || file.SetReadDeadline(time.Time{}) != nil {
		_ = file.Close()
		return nil, StatusNotSupported
	}
	n, err := ioctlGetInt(fd, tiocInQ)
	if err != nil {
		_ = file.Close()
		return nil, StatusUnsuccessful
	}
	return &receiveEvents{receiveMonitor: receiveMonitor{file: file, poll: poll, queued: n}}, StatusSuccess
}

// stopMonitor interrupts a blocked poll without touching the read handle.
func (e *receiveEvents) stopMonitor() {
	_ = e.file.Close()
	e.workers.Wait()
}

// observe counts the bytes still in the terminal without reading them.
func (e *receiveEvents) observe(fd int) error {
	n, err := ioctlGetInt(fd, tiocInQ)
	if err != nil {
		return err
	}
	e.received = e.received || n > e.queued
	e.queued = n
	return nil
}

// begin consumes a remembered arrival or arms a fresh wait under mu.
func (e *receiveEvents) begin(fd uintptr) (bool, error) {
	if err := e.observe(int(fd)); err != nil {
		return false, err
	}
	if e.received {
		e.received = false
		return true, nil
	}
	return false, e.file.SetReadDeadline(time.Time{})
}

// pollInput waits for a new arrival even when earlier bytes remain
// queued. A read or purge that wins the race interrupts the deadline.
func (s *SerialDevice) pollInput(e *receiveEvents) error {
	var observed error
	err := e.poll.Read(func(fd uintptr) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.events != e || e.received {
			return true
		}
		observed = e.observe(int(fd))
		return observed != nil || e.received
	})
	if err != nil {
		return err
	}
	return observed
}

// finish consumes the event under mu, including one saved by a reader.
func (e *receiveEvents) finish(err error) bool {
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) || !e.received {
		return false
	}
	e.received = false
	return true
}

// readAvailable accounts only for bytes taken from the kernel. Bytes
// replayed from an aborted read have already been counted.
func (s *SerialDevice) readAvailable(fd uintptr, buf []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := syscall.Read(int(fd), buf)
	for errors.Is(err, syscall.EINTR) {
		n, err = syscall.Read(int(fd), buf)
	}
	if e := s.events; e != nil && n > 0 {
		fresh := n > e.queued
		e.queued = max(0, e.queued-n)
		if fresh {
			e.received = true
			if e.wait != nil {
				// Count the unread tail of the same arrival before
				// waking the waiter. The read itself proves RXCHAR
				// even if the device has since disconnected.
				_ = e.observe(int(fd))
				_ = e.file.SetReadDeadline(aborted)
			}
		}
	}
	return max(0, n), err
}

// readInput keeps the poller's blocking wait outside mu. Only the
// nonblocking syscall and event accounting need to happen together.
func (s *SerialDevice) readInput(file *os.File, buf []byte) (int, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var errRead error
	err = conn.Read(func(fd uintptr) bool {
		n, errRead = s.readAvailable(fd, buf)
		return !errors.Is(errRead, syscall.EAGAIN)
	})
	if err != nil {
		return 0, err
	}
	if n == 0 && errRead == nil {
		return 0, io.EOF
	}
	return n, errRead
}
