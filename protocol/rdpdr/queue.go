package rdpdr

import (
	"bytes"
	"sync"
)

// Limits on the requests that wait for a device with a [requestQueue].
const (
	// maxQueuedRequests is how many requests can wait.
	maxQueuedRequests = 64
	// maxQueuedRequestBytes is how much request data, such as the data of
	// writes, the waiting requests can hold. One request can exceed it
	// when none waits.
	maxQueuedRequestBytes = 4 << 20
)

// requestQueue runs a device's requests one at a time, in the order they
// arrived, on a goroutine of its own. A drive answers each request before
// it returns, and its reads, writes and listings can wait for a slow disk
// or a network mount. On the caller's goroutine, the session's reader,
// the screen and the sound would wait with them.
type requestQueue struct {
	dev  Device
	done <-chan struct{} // connection lost, even before handler cleanup

	mu      sync.Mutex
	waiting []*IORequest  // requests not yet started, oldest first
	bytes   int           // payload bytes the waiting requests hold
	running bool          // a goroutine is running the queue
	closed  bool          // the handler closed: no request starts
	room    chan struct{} // closed when the queue shrinks or closes; nil unless an add waits
	use     queueUse
}

// queueUse describes how a session used a requestQueue, for the limits
// on what waits.
type queueUse struct {
	requests    int // the requests that were queued
	peakWaiting int // the most that waited at once behind a running one
	peakBytes   int // the most payload bytes they held at once
	largest     int // the largest payload of one request
	stalls      int // how often an add had to wait for room
}

// add queues req and starts a goroutine to run the queue unless one is
// running. While the queue is full it waits, so the server waits as it
// did when requests ran on the caller. After close it drops the request:
// the session is over.
func (q *requestQueue) add(h *Handler, req *IORequest) {
	for first := true; ; first = false {
		room, done := q.tryAdd(h, req, first)
		if done {
			return
		}
		select {
		case <-room:
		case <-q.done:
			return
		}
	}
}

// stopped reports whether the connection or the handler has ended.
// The caller holds mu.
func (q *requestQueue) stopped() bool {
	select {
	case <-q.done:
		return true
	default:
		return q.closed
	}
}

// tryAdd queues req when the queue has room for it and reports true, as
// it does after close without queuing it. Otherwise it returns a channel
// that closes when the queue shrinks or closes, and counts a stall if
// this is the add's first try.
func (q *requestQueue) tryAdd(h *Handler, req *IORequest, first bool) (room <-chan struct{}, done bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.stopped():
		return nil, true
	case len(q.waiting) >= maxQueuedRequests,
		len(q.waiting) > 0 && q.bytes+len(req.Payload) > maxQueuedRequestBytes:
		if first {
			q.use.stalls++
		}
		if q.room == nil {
			q.room = make(chan struct{})
		}
		return q.room, false
	}
	// The request outlives the PDU it came in, whose buffer is reused.
	req.Payload = bytes.Clone(req.Payload)
	q.waiting = append(q.waiting, req)
	q.bytes += len(req.Payload)
	q.use.requests++
	q.use.largest = max(q.use.largest, len(req.Payload))
	if q.running {
		q.use.peakWaiting = max(q.use.peakWaiting, len(q.waiting))
		q.use.peakBytes = max(q.use.peakBytes, q.bytes)
		return nil, true
	}
	q.running = true
	go q.run(h)
	return nil, true
}

// run runs the waiting requests in order until none is left or the queue
// closes.
func (q *requestQueue) run(h *Handler) {
	for {
		req, ok := q.next()
		if !ok {
			return
		}
		q.dev.HandleIRP(h, req)
	}
}

// next takes the oldest waiting request. Without one, as after close, it
// retires the goroutine and reports false. A queue that closed while a
// request ran left the device open for that request: next closes it.
func (q *requestQueue) next() (*IORequest, bool) {
	q.mu.Lock()
	// During reconnect backoff the handler can still be open. Do not
	// start another request for the lost connection in that interval.
	if q.stopped() {
		q.waiting, q.bytes = nil, 0
	}
	if len(q.waiting) == 0 {
		q.running = false
		closed := q.closed
		q.mu.Unlock()
		if closed {
			closeDevice(q.dev)
		}
		return nil, false
	}
	req := q.waiting[0]
	q.waiting[0] = nil // drop the queue's hold on the request
	q.waiting = q.waiting[1:]
	q.bytes -= len(req.Payload)
	q.makeRoom()
	q.mu.Unlock()
	return req, true
}

// close stops the queue. The waiting requests are dropped without an
// answer, since the session is over, and an add that waits returns. It
// closes the device at once when no request is running. Otherwise the
// queue's goroutine closes it when that request returns: a read from a
// disk cannot be interrupted, and closing the session must not wait for
// it. The first close returns how the session used the queue.
func (q *requestQueue) close() queueUse {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return queueUse{}
	}
	q.closed = true
	q.waiting, q.bytes = nil, 0
	q.makeRoom()
	running, use := q.running, q.use
	q.mu.Unlock()
	if !running {
		closeDevice(q.dev)
	}
	return use
}

// makeRoom wakes the adds that wait for the queue. The caller holds mu.
func (q *requestQueue) makeRoom() {
	if q.room != nil {
		close(q.room)
		q.room = nil
	}
}

// closeDevice closes a device that holds resources.
func closeDevice(dev Device) {
	if c, ok := dev.(interface{ Close() }); ok {
		c.Close()
	}
}
