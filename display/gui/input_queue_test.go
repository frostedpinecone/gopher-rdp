//go:build gui

package gui

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// blockingSink records input like [inputRecorder] and blocks its first call
// until release is closed.
type blockingSink struct {
	inputRecorder
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

// newBlockingSink returns a sink that blocks on the first delivered event.
func newBlockingSink() *blockingSink {
	return &blockingSink{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

// gate blocks the first event until release closes.
func (s *blockingSink) gate() {
	s.once.Do(func() {
		close(s.started)
		<-s.release
	})
}

// key blocks on the first call, then records the scancode event.
func (s *blockingSink) key(scancode uint16, pressed, extended bool) {
	s.gate()
	s.inputRecorder.key(scancode, pressed, extended)
}

// pause blocks on the first call, then records Pause.
func (s *blockingSink) pause() {
	s.gate()
	s.inputRecorder.pause()
}

// lockKeys blocks on the first call, then records the lock flags.
func (s *blockingSink) lockKeys(k rdp.LockKeys) {
	s.gate()
	s.inputRecorder.lockKeys(k)
}

// unicode blocks on the first call, then records the UTF-16 unit.
func (s *blockingSink) unicode(unit uint16, pressed bool) {
	s.gate()
	s.inputRecorder.unicode(unit, pressed)
}

// mouse blocks on the first call, then records the pointer event.
func (s *blockingSink) mouse(x, y int, flags uint16) {
	s.gate()
	s.inputRecorder.mouse(x, y, flags)
}

// mouseX blocks on the first call, then records the extended button event.
func (s *blockingSink) mouseX(x, y int, flags uint16) {
	s.gate()
	s.inputRecorder.mouseX(x, y, flags)
}

// wheel blocks on the first call, then records the wheel steps.
func (s *blockingSink) wheel(x, y, steps int, horizontal bool) {
	s.gate()
	s.inputRecorder.wheel(x, y, steps, horizontal)
}

// resize blocks on the first call, then records the resize request.
func (s *blockingSink) resize(width, height int) {
	s.gate()
	s.inputRecorder.resize(width, height)
}

// inputQueueTimeout bounds waits in input queue tests.
const inputQueueTimeout = time.Second

// waitEvents polls r until it has at least want events or inputQueueTimeout
// expires.
func waitEvents(t *testing.T, r *inputRecorder, want int) []string {
	t.Helper()
	deadline := time.Now().Add(inputQueueTimeout)
	for {
		got := r.recorded()
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d events (%q), want %d within %v", len(got), got, want, inputQueueTimeout)
			return nil
		}
		time.Sleep(time.Millisecond)
	}
}

// waitClosed fails if ch does not close within inputQueueTimeout.
func waitClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(inputQueueTimeout):
		t.Fatalf("%s did not close within %v", label, inputQueueTimeout)
	}
}

// TestInputQueueOrderAndCoalescing checks that adjacent mouse moves and
// resizes coalesce while blocked without reordering relative to clicks,
// keys, wheel steps or lock syncs.
func TestInputQueueOrderAndCoalescing(t *testing.T) {
	sink := newBlockingSink()
	q := newInputQueue(sink, nil, nil)
	defer func() {
		q.close()
		waitClosed(t, q.stopped, "input queue worker")
	}()

	// First event enters the sink and holds the worker open.
	q.key(0x1D, true, false)
	waitClosed(t, sink.started, "first event")

	// Queue moves around a drag, keys, all other event kinds, and resizes.
	q.mouse(10, 10, pdu.PtrFlagsMove)
	q.mouse(20, 20, pdu.PtrFlagsMove)
	q.mouse(30, 30, pdu.PtrFlagsMove)
	q.mouse(30, 30, pdu.PtrFlagsDown|pdu.PtrFlagsButton1)
	q.mouse(40, 40, pdu.PtrFlagsMove)
	q.mouse(50, 50, pdu.PtrFlagsMove)
	q.mouse(50, 50, pdu.PtrFlagsButton1)
	q.key(0x1E, true, false)
	q.key(0x1E, false, false)
	q.key(0x48, true, true)
	q.pause()
	q.lockKeys(rdp.CapsLock | rdp.NumLock)
	q.unicode('a', true)
	q.mouseX(50, 50, pdu.PtrXFlagsDown|pdu.PtrXFlagsButton1)
	q.wheel(50, 50, 2, true)
	q.resize(800, 600)
	q.resize(1024, 768)

	close(sink.release)

	want := []string{
		"key 1d down",
		"mouse 30,30 0800",
		"mouse 30,30 9000",
		"mouse 50,50 0800",
		"mouse 50,50 1000",
		"key 1e down",
		"key 1e up",
		"key 48 down extended",
		"pause",
		"locks 06",
		"unicode 0061 down",
		"mousex 50,50 8001",
		"wheel 50,50 2 horizontal=true",
		"resize 1024x768",
	}
	got := waitEvents(t, &sink.inputRecorder, len(want))
	if !slices.Equal(got, want) {
		t.Fatalf("events:\n got: %q\nwant: %q", got, want)
	}
}

// TestInputQueueBoundedDrop checks that enqueuing past inputQueueLimit
// stays non-blocking and drops excess events instead of growing without
// bound.
func TestInputQueueBoundedDrop(t *testing.T) {
	sink := newBlockingSink()
	q := newInputQueue(sink, nil, nil)
	defer func() {
		q.close()
		waitClosed(t, q.stopped, "input queue worker")
	}()

	q.key(0x01, true, false)
	waitClosed(t, sink.started, "first event")

	for i := range inputQueueLimit + 40 {
		q.key(uint16(i+2), true, false)
	}
	close(sink.release)

	wantCount := 1 + inputQueueLimit
	waitEvents(t, &sink.inputRecorder, wantCount)
	// Give the worker a moment to ensure nothing extra arrives.
	q.close()
	waitClosed(t, q.stopped, "input queue worker")
	got := sink.recorded()
	if len(got) != wantCount {
		t.Fatalf("delivered %d events, want %d", len(got), wantCount)
	}
	lastWant := fmt.Sprintf("key %02x down", inputQueueLimit+1)
	if got[len(got)-1] != lastWant {
		t.Errorf("last event %q, want %q", got[len(got)-1], lastWant)
	}
}

// TestInputQueueReleases keeps a press in flight while other inputs fill
// the queue. Each release must precede input sent after the stall.
func TestInputQueueReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newBlockingSink()
		q := newInputQueue(sink, nil, nil)
		defer q.close()
		q.key(0x1d, true, false)
		waitClosed(t, sink.started, "Ctrl press")
		q.key(0x1d, true, true)
		q.mouse(1, 2, pdu.PtrFlagsButton1|pdu.PtrFlagsDown)
		q.mouseX(2, 3, pdu.PtrXFlagsButton2|pdu.PtrXFlagsDown)
		q.unicode(0x1d, true)
		for i := range inputQueueLimit - 4 {
			q.wheel(i, 2, 1, false)
		}
		q.mouseX(5, 6, pdu.PtrXFlagsButton2)
		q.key(0x1d, false, false)
		q.mouse(7, 8, pdu.PtrFlagsButton1)
		q.unicode(0x1d, false)
		q.key(0x1d, false, true)
		// Dropped presses must not buy more space for releases.
		for range 2 * inputQueueLimit {
			q.key(0x1d, true, false)
			q.key(0x1d, false, false)
		}
		close(sink.release)
		synctest.Wait()
		q.pause()
		synctest.Wait()
		got := sink.recorded()
		presses := []string{"key 1d down", "key 1d down extended", "mouse 1,2 9000", "mousex 2,3 8002", "unicode 001d down"}
		if len(got) <= inputQueueLimit || !slices.Equal(got[:5], presses) ||
			got[inputQueueLimit] != "wheel 251,2 1 horizontal=false" {
			t.Fatalf("presses or full queue missing from %d events", len(got))
		}
		want := []string{"mousex 5,6 0002", "key 1d up", "mouse 7,8 1000", "unicode 001d up", "key 1d up extended", "pause"}
		if tail := got[inputQueueLimit+1:]; !slices.Equal(tail, want) {
			t.Fatalf("after draining full queue got %q, want %q", tail, want)
		}
	})
}

// TestInputQueueReconnectReleases fills two consecutive connections
// behind one blocked write. Neither a pending release nor a reservation
// from the first connection may reach the second.
func TestInputQueueReconnectReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newBlockingSink()
		done := make(chan struct{})
		q := newInputQueue(sink, func() <-chan struct{} { return done }, nil)
		defer q.close()
		q.key(0x1d, true, false)
		waitClosed(t, sink.started, "Ctrl press")
		q.mouse(1, 2, pdu.PtrFlagsButton1|pdu.PtrFlagsDown)
		for range inputQueueLimit - 1 {
			q.pause()
		}
		q.key(0x1d, false, false)
		close(done)
		q.clear()
		done = make(chan struct{})
		q.key(0x1e, true, false)
		for range inputQueueLimit - 1 {
			q.pause()
		}
		q.mouse(1, 2, pdu.PtrFlagsButton1)
		q.key(0x1e, false, false)
		close(sink.release)
		synctest.Wait()
		got := sink.recorded()
		if len(got) <= inputQueueLimit || got[0] != "key 1d down" || got[1] != "key 1e down" || got[inputQueueLimit] != "pause" {
			t.Fatalf("missing connection handoff in %d events", len(got))
		}
		if tail := got[inputQueueLimit+1:]; !slices.Equal(tail, []string{"key 1e up"}) {
			t.Fatalf("releases after reconnect %q, want only new key up", tail)
		}
	})
}

// TestInputQueueClearAndStaleConnection checks that clear discards queued
// events and that events tagged with an ended connection are skipped even
// if a replacement connection opens before the worker resumes.
func TestInputQueueClearAndStaleConnection(t *testing.T) {
	t.Run("clear drops queued events", func(t *testing.T) {
		sink := newBlockingSink()
		q := newInputQueue(sink, nil, nil)
		defer func() {
			q.close()
			waitClosed(t, q.stopped, "input queue worker")
		}()

		q.key(0x10, true, false)
		waitClosed(t, sink.started, "first event")

		q.key(0x11, true, false)
		q.clear()
		q.key(0x12, true, false)
		close(sink.release)

		want := []string{"key 10 down", "key 12 down"}
		waitEvents(t, &sink.inputRecorder, len(want))
		q.close()
		waitClosed(t, q.stopped, "input queue worker")
		if got := sink.recorded(); !slices.Equal(got, want) {
			t.Fatalf("events %q, want %q", got, want)
		}
	})

	t.Run("stale connection events skipped", func(t *testing.T) {
		sink := newBlockingSink()
		var mu sync.Mutex
		conn1 := make(chan struct{})
		cur := conn1
		connDone := func() <-chan struct{} {
			mu.Lock()
			defer mu.Unlock()
			return cur
		}

		q := newInputQueue(sink, connDone, nil)
		defer func() {
			q.close()
			waitClosed(t, q.stopped, "input queue worker")
		}()

		q.key(0x10, true, false)
		waitClosed(t, sink.started, "first event")

		// Events queued for conn1 must be skipped once conn1 closes, even
		// without calling clear, while a conn2 event still goes through.
		q.key(0x12, true, false)
		close(conn1)
		// An event queued while conn1 is closed is ignored at enqueue.
		q.key(0x13, true, false)

		conn2 := make(chan struct{})
		mu.Lock()
		cur = conn2
		mu.Unlock()
		q.key(0x14, true, false)

		close(sink.release)

		want := []string{"key 10 down", "key 14 down"}
		waitEvents(t, &sink.inputRecorder, len(want))
		q.close()
		waitClosed(t, q.stopped, "input queue worker")
		if got := sink.recorded(); !slices.Equal(got, want) {
			t.Fatalf("events %q, want %q", got, want)
		}
	})
}

// TestInputQueueCloseAndSessionDone checks that close returns immediately
// even while a write is blocked and that sessionDone stops the worker.
func TestInputQueueCloseAndSessionDone(t *testing.T) {
	t.Run("close while blocked", func(t *testing.T) {
		sink := newBlockingSink()
		q := newInputQueue(sink, nil, nil)
		q.key(0x1E, true, false)
		waitClosed(t, sink.started, "first event")
		q.key(0x1F, true, false)

		done := make(chan struct{})
		go func() {
			q.close()
			close(done)
		}()
		waitClosed(t, done, "close return")
		// Enqueuing after close must not retain events in the slice.
		q.key(0x20, true, false)
		q.mu.Lock()
		pending := len(q.events)
		q.mu.Unlock()
		if pending != 0 {
			t.Errorf("queued %d events after close, want 0", pending)
		}

		close(sink.release)
		waitClosed(t, q.stopped, "worker exit")
		if got := sink.recorded(); !slices.Equal(got, []string{"key 1e down"}) {
			t.Errorf("events %q, want only the in-flight key", got)
		}
	})

	t.Run("sessionDone stops parked worker", func(t *testing.T) {
		sessionDone := make(chan struct{})
		rec := &inputRecorder{}
		q := newInputQueue(rec, nil, sessionDone)
		// Deliver one event so the worker is parked waiting in select.
		q.key(0x1E, true, false)
		waitEvents(t, rec, 1)
		time.Sleep(5 * time.Millisecond)

		close(sessionDone)
		waitClosed(t, q.stopped, "worker exit on sessionDone")
	})
}

// TestGameInputDoesNotBlockOnStalledSocket connects a desktop game to a
// fake server that stops reading, fills the socket so TCP writes block,
// and checks that queuing more input returns promptly and Right Ctrl+F4's
// disconnect path still ends the session immediately. It also checks the
// positive control that normal input reaches the server in order.
func TestGameInputDoesNotBlockOnStalledSocket(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := &rdp.Options{
		Host:             "127.0.0.1",
		Port:             srv.Port(),
		Username:         "u",
		Width:            windowW,
		Height:           windowH,
		HeartbeatTimeout: 0,
	}
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	sess := srv.Next(t, 5*time.Second)

	g := newGame(client, opts, windowW, windowH)
	defer g.closeInput()

	// Positive control: normal input through g.input reaches the server.
	g.input.key(0x1E, true, false)
	if err := sess.TLS.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	hdr := make([]byte, 4)
	if _, err := sess.TLS.Read(hdr); err != nil {
		t.Fatalf("reading first input packet: %v", err)
	}
	if binary.BigEndian.Uint16(hdr[2:4]) < 4 {
		t.Fatalf("unexpected TPKT header %x", hdr)
	}

	// Shrink the server receive buffer and fill the TCP buffers until a
	// direct client write genuinely blocks in the kernel (confirming the
	// stall before asserting that g.input stays non-blocking).
	if tc, ok := sess.Raw.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096)
	}
	stallDone := make(chan struct{})
	stalled := make(chan struct{})
	go func() {
		defer close(stallDone)
		for {
			wrote := make(chan error, 1)
			go func() { wrote <- client.SendMouseWheel(0, 0, 64, false) }()
			select {
			case err := <-wrote:
				if err != nil {
					return
				}
			case <-time.After(50 * time.Millisecond):
				close(stalled)
				<-wrote
				return
			}
		}
	}()
	select {
	case <-stalled:
	case <-stallDone:
		t.Fatal("client write failed before socket stalled")
	case <-time.After(5 * time.Second):
		_ = client.Close()
		t.Fatal("socket did not stall within 5s")
	}

	// With the TCP write path blocked, g.input must return immediately.
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.input.mouse(20, 20, pdu.PtrFlagsMove)
		g.input.key(0x1E, true, false)
		g.input.wheel(10, 10, 1, false)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		// Release the blocked write before failing so go test never hangs.
		_ = client.Close()
		<-stallDone
		t.Fatal("g.input blocked the caller on a stalled socket")
	}

	// The disconnect shortcut path must end the session immediately.
	disconnected := make(chan struct{})
	go func() {
		g.disconnect()
		close(disconnected)
	}()
	waitClosed(t, disconnected, "g.disconnect")
	waitClosed(t, client.SessionDone(), "client.SessionDone")
	waitClosed(t, stallDone, "stalled writer")
	if cause := client.DisconnectCause(); !errors.Is(cause, display.ErrDisconnectShortcut) {
		t.Errorf("disconnect cause %v, want %v", cause, display.ErrDisconnectShortcut)
	}
	waitClosed(t, g.inputQueue.stopped, "inputQueue worker")
}

// TestGameClearInputOnReconnecting checks that the game's OnReconnecting
// callback discards queued input before the replacement connection sends
// anything.
func TestGameClearInputOnReconnecting(t *testing.T) {
	opts := &rdp.Options{Host: "session.test", Width: windowW, Height: windowH}
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	g := newGame(client, opts, windowW, windowH)
	g.closeInput()
	waitClosed(t, g.inputQueue.stopped, "initial worker")

	sink := newBlockingSink()
	q := newInputQueue(sink, nil, client.SessionDone())
	g.input, g.inputQueue = q, q

	g.input.key(0x10, true, false)
	waitClosed(t, sink.started, "first event")
	g.input.key(0x11, true, false)

	g.client.GetOnReconnecting()()
	g.input.key(0x12, true, false)
	close(sink.release)

	want := []string{"key 10 down", "key 12 down"}
	waitEvents(t, &sink.inputRecorder, len(want))
	g.closeInput()
	waitClosed(t, q.stopped, "input queue worker")
	if got := sink.recorded(); !slices.Equal(got, want) {
		t.Fatalf("events %q, want %q", got, want)
	}
}
