//go:build windows

package rdpdr

import (
	"errors"
	"runtime"

	"golang.org/x/sys/windows"
)

// receiveMonitor lets the serial driver remember arrivals between calls
// to WaitCommEvent. Only one wait at a time uses the manual-reset event.
type receiveMonitor struct {
	handle windows.Handle
	ov     windows.Overlapped
	result uint32
	pins   runtime.Pinner
}

// newReceiveEvents changes the driver's mask while mu prevents the
// previous wait from publishing a result. SetCommMask itself releases
// that wait with zero, even when the new mask matches the old one.
func (s *SerialDevice) newReceiveEvents(enable bool) (*receiveEvents, uint32) {
	h := windows.Handle(s.fd)
	if !enable {
		if s.events != nil && windows.SetCommMask(h, 0) != nil {
			return nil, StatusUnsuccessful
		}
		return nil, StatusSuccess
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, StatusInsufficientResources
	}
	if windows.SetCommMask(h, windows.EV_RXCHAR) != nil {
		_ = windows.CloseHandle(event)
		return nil, StatusUnsuccessful
	}
	e := &receiveEvents{}
	e.handle, e.ov.HEvent = h, event
	e.pins.Pin(&e.ov)
	e.pins.Pin(&e.result)
	return e, StatusSuccess
}

// stopMonitor cancels only this wait. The driver can still access ov
// and result until GetOverlappedResult returns, even after cancellation.
func (e *receiveEvents) stopMonitor() {
	if e.wait != nil {
		_ = windows.CancelIoEx(e.handle, &e.ov)
	}
	e.workers.Wait()
	e.pins.Unpin()
	_ = windows.CloseHandle(e.ov.HEvent)
}

// begin submits the wait before a mask change or close can intervene.
func (e *receiveEvents) begin(_ uintptr) (bool, error) {
	e.result = 0
	e.ov = windows.Overlapped{HEvent: e.ov.HEvent}
	err := windows.WaitCommEvent(e.handle, &e.result, &e.ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	if err == nil && e.result&windows.EV_RXCHAR == 0 {
		return false, windows.ERROR_INVALID_DATA
	}
	return err == nil, err
}

// pollInput waits for the driver without holding either port lock.
func (s *SerialDevice) pollInput(e *receiveEvents) error {
	var ignored uint32
	return windows.GetOverlappedResult(e.handle, &e.ov, &ignored, true)
}

// finish checks the event mask only after the driver has finished.
func (e *receiveEvents) finish(err error) bool {
	return err == nil && e.result&windows.EV_RXCHAR != 0
}

// serialIO uses a separate completion event for each read and write.
// With a synchronous handle a pending wait could block the very control
// request that should cancel it. Submit under mu so neither close nor
// purge can miss a request between checking its generation and issuing it.
func (s *SerialDevice) serialIO(ph portHandle, data []byte, write bool) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(event) }()
	ov := windows.Overlapped{HEvent: event}
	var pins runtime.Pinner
	pins.Pin(&ov)
	pins.Pin(&data[0])
	defer pins.Unpin()

	h := windows.Handle(ph.fd)
	var n uint32
	s.mu.Lock()
	switch {
	case s.fd != ph.fd, write && s.writeCancels != ph.writeCancels, !write && s.readAborts != ph.readAborts:
		err = windows.ERROR_OPERATION_ABORTED
	case write:
		err = windows.WriteFile(h, data, &n, &ov)
	default:
		err = windows.ReadFile(h, data, &n, &ov)
	}
	pending := errors.Is(err, windows.ERROR_IO_PENDING)
	if pending {
		s.inFlight.Add(1)
	}
	s.mu.Unlock()
	if pending {
		defer s.inFlight.Done()
		err = windows.GetOverlappedResult(h, &ov, &n, true)
	}
	return int(n), err
}
