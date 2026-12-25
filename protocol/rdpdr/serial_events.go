package rdpdr

import "sync"

// receiveEvents belongs to one successful SET_WAIT_MASK. A port can
// have one pending wait. A worker that already claimed a reply may
// still be sending it when a new wait arrives.
type receiveEvents struct {
	receiveMonitor
	wait    *serialWait // protected by the port's mu until detached
	workers sync.WaitGroup
}

// serialWait keeps only the routing fields of a pending request.
type serialWait struct {
	h          *Handler
	device     uint32
	completion uint32
}

// setReceiveMask replaces the monitor only after the new mask succeeds.
// Caller holds s.life. The worker needs mu to claim a reply, so join
// the previous monitor outside mu.
func (s *SerialDevice) setReceiveMask(enable bool) uint32 {
	s.mu.Lock()
	next, status := s.newReceiveEvents(enable)
	if status != StatusSuccess {
		s.mu.Unlock()
		return status
	}
	old := s.events
	s.events = next
	s.mu.Unlock()
	if old != nil {
		old.stop(StatusSuccess, false)
	}
	return StatusSuccess
}

// stop wakes a detached monitor and joins any reply it already claimed.
// A mask change returns a zero mask. Only explicit close cancels the IRP.
func (e *receiveEvents) stop(status uint32, shutdown bool) {
	e.stopMonitor()
	w := e.wait
	if w == nil || shutdown {
		return
	}
	if status == StatusSuccess {
		replyMask(w.h, w.device, w.completion, 0)
	} else {
		w.h.sendIOCompletion(w.device, w.completion, status, make([]byte, lengthField))
	}
}

// waitForInput takes a remembered event immediately or leaves one
// waiter in the poller. Caller holds s.life through worker startup.
func (s *SerialDevice) waitForInput(h *Handler, req *IORequest) {
	s.mu.Lock()
	e := s.events
	if e.wait != nil {
		s.mu.Unlock()
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	ready, err := e.begin(s.fd)
	if !ready && err == nil {
		e.wait = &serialWait{h: h, device: req.DeviceID, completion: req.CompletionID}
		s.mu.Unlock()
		e.workers.Go(func() { s.awaitInput(e) })
		return
	}
	s.mu.Unlock()
	if err != nil {
		replyZeroed(h, req, StatusUnsuccessful, lengthField)
		return
	}
	replyMask(h, req.DeviceID, req.CompletionID, serialRXChar)
}

// awaitInput leaves the reply to stop if a SET, reset or close won.
func (s *SerialDevice) awaitInput(e *receiveEvents) {
	err := s.pollInput(e)
	s.mu.Lock()
	if s.events != e {
		s.mu.Unlock()
		return
	}
	w := e.wait
	e.wait = nil
	received := e.finish(err)
	s.mu.Unlock()
	if received {
		replyMask(w.h, w.device, w.completion, serialRXChar)
	} else {
		w.h.sendIOCompletion(w.device, w.completion, StatusUnsuccessful, make([]byte, lengthField))
	}
}
