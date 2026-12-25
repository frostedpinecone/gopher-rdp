//go:build gui

package gui

import (
	"log/slog"
	"sync"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// inputQueueLimit caps ordinary events while a network write is stalled.
const inputQueueLimit = 256

// maxHeldControls allows a blocked press and a full queue of distinct
// presses. Each reserves at most one extra slot for its matching release.
const maxHeldControls = inputQueueLimit + 1

// inputControl identifies a key or button independently of its position
// or press state. Left and right Ctrl share a scancode.
type inputControl struct {
	kind     inputKind
	code     uint16
	extended bool
}

// inputKind identifies which [inputSink] method a queued event calls.
type inputKind uint8

// Input event kinds delivered by [inputQueue].
const (
	// inputKindKey sends a scancode press or release.
	inputKindKey inputKind = iota
	// inputKindPause sends the Pause key sequence.
	inputKindPause
	// inputKindLockKeys sends a toggle-key Synchronize event.
	inputKindLockKeys
	// inputKindUnicode sends one UTF-16 code unit press or release.
	inputKindUnicode
	// inputKindMouse sends a pointer move or standard button event.
	inputKindMouse
	// inputKindMouseX sends an extended mouse button event.
	inputKindMouseX
	// inputKindWheel sends mouse wheel steps.
	inputKindWheel
	// inputKindResize requests a new desktop size.
	inputKindResize
)

// inputEvent holds the arguments of one queued [inputSink] call.
type inputEvent struct {
	kind       inputKind
	done       <-chan struct{}
	scancode   uint16
	unit       uint16
	flags      uint16
	locks      rdp.LockKeys
	x, y       int
	steps      int
	width      int
	height     int
	pressed    bool
	extended   bool
	horizontal bool
}

// isMouseMove reports whether e is a pointer move without a button change.
func (e inputEvent) isMouseMove() bool {
	return e.kind == inputKindMouse && e.flags == pdu.PtrFlagsMove
}

// coalescesWith reports whether e supersedes an adjacent queued event prev
// without reordering relative to clicks, keys or wheel steps.
func (e inputEvent) coalescesWith(prev inputEvent) bool {
	if e.isMouseMove() && prev.isMouseMove() {
		return true
	}
	return e.kind == inputKindResize && prev.kind == inputKindResize
}

// inputQueue forwards desktop viewer input to dst on a worker goroutine so
// blocked network writes never stall Ebitengine's Update loop.
type inputQueue struct {
	dst         inputSink
	connDone    func() <-chan struct{}
	sessionDone <-chan struct{}
	wake        chan struct{}
	stop        chan struct{}
	stopped     chan struct{}
	closeOnce   sync.Once

	mu     sync.Mutex
	closed bool
	events []inputEvent
	held   map[inputControl]bool // projected state after all accepted events
}

// newInputQueue returns a running queue that delivers events to dst until
// close is called or sessionDone closes. connDone, when non-nil, returns
// the current connection's done channel so events from a lost connection
// are skipped after reconnect.
func newInputQueue(
	dst inputSink,
	connDone func() <-chan struct{},
	sessionDone <-chan struct{},
) *inputQueue {
	q := &inputQueue{
		dst:         dst,
		connDone:    connDone,
		sessionDone: sessionDone,
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		stopped:     make(chan struct{}),
		held:        make(map[inputControl]bool),
	}
	go q.run()
	return q
}

// newClientInputQueue returns an [inputQueue] backed by client.
func newClientInputQueue(client *rdp.Client, log *slog.Logger) *inputQueue {
	return newInputQueue(clientSink{client, log}, client.Done, client.SessionDone())
}

// key queues a scancode event.
func (q *inputQueue) key(scancode uint16, pressed, extended bool) {
	q.enqueue(inputEvent{
		kind:     inputKindKey,
		scancode: scancode,
		pressed:  pressed,
		extended: extended,
	})
}

// pause queues the Pause key sequence.
func (q *inputQueue) pause() {
	q.enqueue(inputEvent{kind: inputKindPause})
}

// lockKeys queues a toggle-key Synchronize event.
func (q *inputQueue) lockKeys(keys rdp.LockKeys) {
	q.enqueue(inputEvent{kind: inputKindLockKeys, locks: keys})
}

// unicode queues a Unicode key event.
func (q *inputQueue) unicode(unit uint16, pressed bool) {
	q.enqueue(inputEvent{kind: inputKindUnicode, unit: unit, pressed: pressed})
}

// mouse queues a pointer move or standard button event.
func (q *inputQueue) mouse(x, y int, flags uint16) {
	q.enqueue(inputEvent{kind: inputKindMouse, x: x, y: y, flags: flags})
}

// mouseX queues an extended mouse button event.
func (q *inputQueue) mouseX(x, y int, flags uint16) {
	q.enqueue(inputEvent{kind: inputKindMouseX, x: x, y: y, flags: flags})
}

// wheel queues mouse wheel steps.
func (q *inputQueue) wheel(x, y, steps int, horizontal bool) {
	q.enqueue(inputEvent{
		kind:       inputKindWheel,
		x:          x,
		y:          y,
		steps:      steps,
		horizontal: horizontal,
	})
}

// resize queues a desktop resize request.
func (q *inputQueue) resize(width, height int) {
	q.enqueue(inputEvent{kind: inputKindResize, width: width, height: height})
}

// enqueue appends ev without blocking. Adjacent pointer moves and resizes
// coalesce in place. Releases stay in the same FIFO as ordinary events.
func (q *inputQueue) enqueue(ev inputEvent) {
	if q.connDone != nil {
		ev.done = q.connDone()
	}
	q.mu.Lock()
	// A reconnect may have cleared the queue after we read connDone.
	// Check under the same lock before reserving space for a release.
	if q.closed || closedChan(ev.done) {
		q.mu.Unlock()
		return
	}
	if n := len(q.events); n > 0 && ev.coalescesWith(q.events[n-1]) {
		q.events[n-1] = ev
	} else if q.accept(ev, n < inputQueueLimit) {
		q.events = append(q.events, ev)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// accept reserves a release for each accepted press, including the one
// currently being written. Repeats share that reservation. The caller
// holds mu, and len(events) + len(held) stays bounded even on overflow.
func (q *inputQueue) accept(ev inputEvent, room bool) bool {
	control := inputControl{kind: ev.kind}
	down := ev.pressed
	switch ev.kind {
	case inputKindKey:
		control.code, control.extended = ev.scancode, ev.extended
	case inputKindUnicode:
		control.code = ev.unit
	case inputKindMouse:
		if ev.isMouseMove() {
			return room
		}
		control.code = ev.flags &^ pdu.PtrFlagsDown
		down = ev.flags&pdu.PtrFlagsDown != 0
	case inputKindMouseX:
		control.code = ev.flags &^ pdu.PtrXFlagsDown
		down = ev.flags&pdu.PtrXFlagsDown != 0
	default:
		return room
	}
	if !down {
		held := q.held[control]
		delete(q.held, control)
		return room || held
	}
	if !room || len(q.held) >= maxHeldControls && !q.held[control] {
		return false
	}
	q.held[control] = true
	return true
}

// clear discards queued events that have not started writing yet.
func (q *inputQueue) clear() {
	q.mu.Lock()
	clear(q.events)
	q.events = q.events[:0]
	clear(q.held)
	q.mu.Unlock()
}

// close stops accepting new input, drops queued events and signals the
// worker to exit once any in-flight write returns.
func (q *inputQueue) close() {
	q.closeOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		clear(q.events)
		q.events = nil
		clear(q.held)
		q.mu.Unlock()
		close(q.stop)
	})
}

// run drains queued events on the worker goroutine until close or
// sessionDone stops it.
func (q *inputQueue) run() {
	defer close(q.stopped)
	for {
		ev, ok := q.next()
		if !ok {
			return
		}
		if closedChan(ev.done) {
			continue
		}
		q.dispatch(ev)
	}
}

// next returns the oldest queued event, or waits until one arrives or
// shutdown ends the queue.
func (q *inputQueue) next() (inputEvent, bool) {
	for {
		if closedChan(q.sessionDone) {
			return inputEvent{}, false
		}
		q.mu.Lock()
		if q.closed {
			q.events = nil
			q.mu.Unlock()
			return inputEvent{}, false
		}
		if len(q.events) > 0 {
			ev := q.events[0]
			copy(q.events, q.events[1:])
			q.events[len(q.events)-1] = inputEvent{}
			q.events = q.events[:len(q.events)-1]
			q.mu.Unlock()
			return ev, true
		}
		q.mu.Unlock()

		select {
		case <-q.wake:
		case <-q.stop:
			return inputEvent{}, false
		case <-q.sessionDone:
			return inputEvent{}, false
		}
	}
}

// dispatch forwards one event to dst.
func (q *inputQueue) dispatch(ev inputEvent) {
	switch ev.kind {
	case inputKindKey:
		q.dst.key(ev.scancode, ev.pressed, ev.extended)
	case inputKindPause:
		q.dst.pause()
	case inputKindLockKeys:
		q.dst.lockKeys(ev.locks)
	case inputKindUnicode:
		q.dst.unicode(ev.unit, ev.pressed)
	case inputKindMouse:
		q.dst.mouse(ev.x, ev.y, ev.flags)
	case inputKindMouseX:
		q.dst.mouseX(ev.x, ev.y, ev.flags)
	case inputKindWheel:
		q.dst.wheel(ev.x, ev.y, ev.steps, ev.horizontal)
	case inputKindResize:
		q.dst.resize(ev.width, ev.height)
	}
}

// closedChan reports whether ch is non-nil and already closed.
func closedChan(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
