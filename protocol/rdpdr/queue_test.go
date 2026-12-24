package rdpdr

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// heldDeviceID is the device ID of a [heldDevice].
const heldDeviceID = 9

// heldDevice is a device whose requests wait for the test: each reports
// its completion ID on started, waits for a value on hold or for hold to
// close, and answers with its payload.
type heldDevice struct {
	started chan uint32
	hold    chan struct{}
	free    sync.Once
	closes  atomic.Int32
}

// ID returns heldDeviceID.
func (d *heldDevice) ID() uint32 { return heldDeviceID }

// Type returns DeviceTypeDisk.
func (d *heldDevice) Type() uint32 { return DeviceTypeDisk }

// Name returns the device's name.
func (d *heldDevice) Name() string { return "held" }

// HandleIRP reports the request, waits for the test and answers.
func (d *heldDevice) HandleIRP(h *Handler, req *IORequest) {
	d.started <- req.CompletionID
	<-d.hold
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, req.Payload)
}

// Close counts the call.
func (d *heldDevice) Close() { d.closes.Add(1) }

// heldQueue is a handler with a heldDevice behind a requestQueue, and
// the completions the handler sent. Its methods run in a synctest
// bubble.
type heldQueue struct {
	t   *testing.T
	h   *Handler
	dev *heldDevice
	q   *requestQueue

	mu   sync.Mutex
	sent [][]byte
}

// newHeldQueue returns a handler whose device heldDeviceID has a
// queue.
func newHeldQueue(t *testing.T) *heldQueue {
	t.Helper()
	qh := &heldQueue{t: t, dev: &heldDevice{started: make(chan uint32, 2*maxQueuedRequests), hold: make(chan struct{})}}
	qh.h = NewHandler(func(p []byte) error {
		qh.mu.Lock()
		defer qh.mu.Unlock()
		qh.sent = append(qh.sent, slices.Clone(p))
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	qh.q = &requestQueue{dev: qh.dev}
	qh.h.devices[heldDeviceID], qh.h.queues[heldDeviceID] = qh.dev, qh.q
	return qh
}

// heldRequest builds a Device I/O Request for the held device.
func heldRequest(completion uint32, payload []byte) []byte {
	return pdu(ComponentRDPDR, PakIDDeviceIORequest, le32(heldDeviceID), le32(0), le32(completion), le32(IrpRead), le32(0), payload)
}

// deliver passes a message to the handler on a goroutine of its own, as
// the session's reader would, and returns a channel that closes when
// ProcessPDU returns. It waits until every goroutine has gone as far as
// it can.
func (qh *heldQueue) deliver(message []byte) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		qh.h.ProcessPDU(message)
	}()
	synctest.Wait()
	return done
}

// accept delivers a request and fails unless ProcessPDU returned.
func (qh *heldQueue) accept(completion uint32, payload []byte) {
	qh.t.Helper()
	if !isClosed(qh.deliver(heldRequest(completion, payload))) {
		qh.failf("ProcessPDU waited with request %d", completion)
	}
}

// failf releases every waiting goroutine, so that the bubble can end, and
// fails the test.
func (qh *heldQueue) failf(format string, args ...any) {
	qh.t.Helper()
	qh.h.Close()
	qh.q.close()
	qh.q.mu.Lock()
	qh.q.makeRoom()
	qh.q.mu.Unlock()
	qh.dev.free.Do(func() { close(qh.dev.hold) })
	qh.t.Fatalf(format, args...)
}

// running returns the completion IDs of the requests that started since
// the last call, once every goroutine has gone as far as it can.
func (qh *heldQueue) running() []uint32 {
	synctest.Wait()
	var ids []uint32
	for {
		select {
		case id := <-qh.dev.started:
			ids = append(ids, id)
		default:
			return ids
		}
	}
}

// release lets n held requests answer, one after the other.
func (qh *heldQueue) release(n int) {
	for range n {
		qh.dev.hold <- struct{}{}
	}
	synctest.Wait()
}

// answers returns the completion ID and output of each completion sent.
func (qh *heldQueue) answers() (ids []uint32, outputs [][]byte) {
	qh.mu.Lock()
	defer qh.mu.Unlock()
	for _, p := range qh.sent {
		ids = append(ids, binary.LittleEndian.Uint32(p[8:12]))
		outputs = append(outputs, p[16:])
	}
	return ids, outputs
}

// busy reports whether a goroutine is running the queue.
func (qh *heldQueue) busy() bool {
	qh.q.mu.Lock()
	defer qh.q.mu.Unlock()
	return qh.q.running
}

// isClosed reports whether done is closed.
func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// counted returns the numbers from first to last.
func counted(first, last uint32) []uint32 {
	var ids []uint32
	for id := first; id <= last; id++ {
		ids = append(ids, id)
	}
	return ids
}

// TestRequestQueueOrder gives a queued device two requests while it is
// busy with the first. ProcessPDU returns for both, the second starts
// only after the first answered, with the payload it arrived with
// although its buffer changed since, and the answers keep the order. A
// queue that ran empty starts again for the next request.
func TestRequestQueueOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newHeldQueue(t)
		qh.accept(1, []byte("first"))
		second := heldRequest(2, []byte("second"))
		if !isClosed(qh.deliver(second)) {
			qh.failf("ProcessPDU waited with request 2")
		}
		// The session's reader reuses its buffer for the next packet.
		for i := range second {
			second[i] = 0xEE
		}
		if got := qh.running(); !slices.Equal(got, []uint32{1}) {
			qh.failf("requests %v started, want only 1 while it is held", got)
		}
		qh.release(1)
		if got := qh.running(); !slices.Equal(got, []uint32{2}) {
			qh.failf("requests %v started after the first answered, want 2", got)
		}
		qh.release(1)
		if qh.busy() {
			qh.failf("a goroutine still runs the empty queue")
		}
		qh.accept(3, []byte("third"))
		if got := qh.running(); !slices.Equal(got, []uint32{3}) {
			qh.failf("requests %v started on the emptied queue, want 3", got)
		}
		qh.release(1)
		ids, outputs := qh.answers()
		want := [][]byte{[]byte("first"), []byte("second"), []byte("third")}
		if !slices.Equal(ids, []uint32{1, 2, 3}) || !slices.EqualFunc(outputs, want, bytes.Equal) {
			t.Errorf("answers %v with %q, want 1, 2 and 3 with %q", ids, outputs, want)
		}
		if qh.busy() || qh.dev.closes.Load() != 0 {
			t.Errorf("queue busy %t, device closed %d times; want an idle queue and an open device", qh.busy(), qh.dev.closes.Load())
		}
	})
}

// TestRequestQueueFull fills the queue behind a held request. The next
// request makes ProcessPDU wait until a request leaves the queue, and
// every request is answered in order.
func TestRequestQueueFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newHeldQueue(t)
		last := uint32(maxQueuedRequests + 1)
		for id := uint32(1); id <= last; id++ {
			qh.accept(id, nil)
		}
		waiting := qh.deliver(heldRequest(last+1, nil))
		if isClosed(waiting) {
			qh.failf("ProcessPDU returned with %d requests waiting, want it to wait", maxQueuedRequests+1)
		}
		qh.release(1)
		if !isClosed(waiting) {
			qh.failf("ProcessPDU still waits after a request left the queue")
		}
		qh.release(int(last))
		if ids, _ := qh.answers(); !slices.Equal(ids, counted(1, last+1)) {
			t.Errorf("answers %v, want 1 to %d in order", ids, last+1)
		}
	})
}

// TestRequestQueueBytes lets a request larger than the queue's byte
// limit wait alone, and makes ProcessPDU wait with one that would exceed
// the limit beside another.
func TestRequestQueueBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newHeldQueue(t)
		large := make([]byte, maxQueuedRequestBytes+1)
		qh.accept(1, nil)   // held
		qh.accept(2, large) // waits alone
		waiting := qh.deliver(heldRequest(3, []byte{1}))
		if isClosed(waiting) {
			qh.failf("ProcessPDU returned with %d bytes waiting, want it to wait", len(large)+1)
		}
		qh.release(1) // request 2 starts and leaves the queue
		if !isClosed(waiting) {
			qh.failf("ProcessPDU still waits after the large request left the queue")
		}
		qh.release(2)
		ids, outputs := qh.answers()
		if !slices.Equal(ids, []uint32{1, 2, 3}) || len(outputs[1]) != len(large) {
			t.Errorf("answers %v, the second with %d bytes; want 1, 2 and 3 and %d bytes", ids, len(outputs[1]), len(large))
		}
	})
}

// TestRequestQueueClose closes the handler while a request is held, one
// waits and a ProcessPDU waits for the full queue. Close returns at
// once, the waiting ProcessPDU returns, and no other request starts. The
// device stays open for the held request and closes once it answered,
// and only once after a second Close.
func TestRequestQueueClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newHeldQueue(t)
		last := uint32(maxQueuedRequests + 1)
		for id := uint32(1); id <= last; id++ {
			qh.accept(id, nil)
		}
		waiting := qh.deliver(heldRequest(last+1, nil))
		if got := qh.running(); isClosed(waiting) || !slices.Equal(got, []uint32{1}) {
			qh.failf("requests %v started and ProcessPDU returned %t; want 1 held and a full queue", got, isClosed(waiting))
		}

		if !isClosed(qh.closing()) {
			qh.failf("Close waited for the held request")
		}
		if !isClosed(waiting) {
			qh.failf("ProcessPDU still waits for the closed queue")
		}
		if n := qh.dev.closes.Load(); n != 0 {
			qh.failf("device closed %d times under the held request", n)
		}
		qh.release(1)
		if got := qh.running(); len(got) != 0 || qh.busy() {
			qh.failf("requests %v started after Close, queue busy %t", got, qh.busy())
		}
		if n := qh.dev.closes.Load(); n != 1 {
			qh.failf("device closed %d times after its request answered, want once", n)
		}

		qh.h.Close()
		qh.accept(last+2, nil)
		if got, n := qh.running(), qh.dev.closes.Load(); len(got) != 0 || n != 1 {
			qh.failf("after a second Close and a late request: started %v, device closed %d times", got, n)
		}
		if ids, _ := qh.answers(); !slices.Equal(ids, []uint32{1}) {
			t.Errorf("answers %v, want only the held request's", ids)
		}
	})
}

// closing closes the handler on a goroutine of its own and returns a
// channel that closes when Close returns.
func (qh *heldQueue) closing() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		qh.h.Close()
	}()
	synctest.Wait()
	return done
}

// TestRequestQueueCloseIdle closes a handler whose queued device is idle:
// the device is closed when Close returns.
func TestRequestQueueCloseIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		qh := newHeldQueue(t)
		qh.accept(1, nil)
		qh.release(1)
		qh.h.Close()
		if n := qh.dev.closes.Load(); n != 1 || qh.busy() {
			t.Errorf("device closed %d times, queue busy %t; want one close and an idle queue", n, qh.busy())
		}
	})
}

// TestDriveQueue gives each drive a queue of its own and none to a
// port, which answers from its own goroutines.
func TestDriveQueue(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), "PC")
	t.Cleanup(h.Close)
	h.AddDrive(1, "a", t.TempDir(), false)
	h.AddDrive(2, "b", t.TempDir(), true)
	h.AddSerial(3, "COM1", "/dev/null")
	for id := uint32(1); id <= 2; id++ {
		if q := h.queues[id]; q == nil || q.dev != h.devices[id] {
			t.Errorf("drive %d has queue %v, want one for its device", id, q)
		}
	}
	if len(h.queues) != 2 {
		t.Errorf("%d queues, want one for each drive only", len(h.queues))
	}
}
