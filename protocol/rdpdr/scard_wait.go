package rdpdr

import "slices"

// scardCall owns its decoded arguments. A wait is cancellable by context.
// A card call follows pending operations on that handle, including handle
// zero. BeginTransaction is both. EndTransaction bypasses the queue.
type scardCall struct {
	ctx, handle uint32
	wait, card  bool
	run         func() (func(*ndrW), uint32)
	undo        func() // release an acquisition made after a successful Cancel
}

// scardJob retains only the completion IDs from the original IRP.
type scardJob struct {
	scardCall
	h          *Handler
	req        IORequest
	op         scardOp
	queued     bool          // still behind another call on this card
	cancelling chan struct{} // pending Cancel decision for this wait
	cancelled  bool          // guarded by the device lock
}

// firstCardCall finds the head of a card's queue with the device locked.
// The shared wait budget bounds the scan.
func (s *SmartcardDevice) firstCardCall(handle uint32) *scardJob {
	for _, j := range s.pending {
		if j.card && j.handle == handle {
			return j
		}
	}
	return nil
}

// dispatch registers waits before the next request can cancel them.
// Calls on a busy card join its existing worker in arrival order.
func (s *SmartcardDevice) dispatch(h *Handler, req *IORequest, op scardOp, call scardCall) {
	if call.run == nil {
		s.answer(h, req, op, nil, ScardEInvalidParameter)
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	queued := call.card && s.firstCardCall(call.handle) != nil
	if !call.wait && !queued {
		s.mu.Unlock()
		fill, rc := call.run()
		s.answer(h, req, op, fill, rc)
		return
	}
	if len(s.pending) >= maxScardWaits {
		s.mu.Unlock()
		s.reply(h, req, ScardEServerTooBusy, nil, op.zero)
		return
	}
	j := &scardJob{scardCall: call, h: h, op: op, queued: queued,
		req: IORequest{DeviceID: req.DeviceID, CompletionID: req.CompletionID}}
	s.pending = append(s.pending, j)
	s.mu.Unlock()
	if !queued {
		// Hand off to the worker before reading a possible Cancel. Never
		// wait for the reader, which can be held by another application.
		started := make(chan struct{})
		go s.runCalls(j, started)
		<-started
	}
}

// runCalls runs a single reader wait or drains one card's queue.
func (s *SmartcardDevice) runCalls(j *scardJob, started chan struct{}) {
	for j != nil {
		s.mu.Lock()
		// Native cancellation can wake the preceding Begin before
		// Cancel returns. Do not start another affected wait meanwhile.
		for !s.closed && j.cancelling != nil {
			done := j.cancelling
			s.mu.Unlock()
			<-done
			s.mu.Lock()
		}
		closed, cancelled := s.closed, j.cancelled
		s.mu.Unlock()
		if started != nil {
			close(started)
			started = nil
		}
		if closed {
			return
		}
		var fill func(*ndrW)
		var rc uint32
		if !cancelled {
			fill, rc = j.run()
		}
		next, reply := s.finishCall(j, !cancelled && rc == ScardSuccess)
		if reply {
			s.answer(j.h, &j.req, j.op, fill, rc)
		}
		j = next
	}
}

// finishCall arbitrates completion with cancellation. Keep the slot
// and card until a late acquisition has been released, then free the
// slot before sending the reply so the server can reuse it immediately.
func (s *SmartcardDevice) finishCall(j *scardJob, success bool) (*scardJob, bool) {
	s.mu.Lock()
	if !s.closed && j.cancelled && success && j.undo != nil {
		s.mu.Unlock()
		j.undo()
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	i := slices.Index(s.pending, j)
	s.pending = slices.Delete(s.pending, i, i+1)
	var next *scardJob
	if j.card {
		next = s.firstCardCall(j.handle)
		if next != nil {
			next.queued = false
		}
	}
	return next, !j.cancelled
}

// cancelWaits snapshots the context's waits before native cancellation.
// On success, complete even waits missed by the backend. A worker still
// in the backend keeps its slot until it returns, without a second reply.
func (s *SmartcardDevice) cancelWaits(ctx uint32) uint32 {
	done := make(chan struct{})
	s.mu.Lock()
	for _, j := range s.pending {
		if j.wait && j.ctx == ctx && !j.cancelled {
			j.cancelling = done
		}
	}
	s.mu.Unlock()
	rc := s.backend.Cancel(ctx)
	s.mu.Lock()
	var cancelled []*scardJob
	for _, j := range s.pending {
		if j.cancelling != done {
			continue
		}
		j.cancelling = nil
		if rc == ScardSuccess {
			j.cancelled = true
			cancelled = append(cancelled, j)
		}
	}
	s.pending = slices.DeleteFunc(s.pending, func(j *scardJob) bool {
		return j.queued && j.cancelled
	})
	close(done)
	s.mu.Unlock()
	for _, j := range cancelled {
		s.answer(j.h, &j.req, j.op, nil, ScardECancelled)
	}
	return rc
}
