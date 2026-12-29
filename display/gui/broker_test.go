//go:build gui

package gui

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// TestBrokerResizeDuringDisconnect checks that a proposal made while the
// session is down changes neither the client's desktop and monitors nor
// what the window shows.
func TestBrokerResizeDuringDisconnect(t *testing.T) {
	opts := &rdp.Options{Host: "session.test", Width: 640, Height: 480}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var log bytes.Buffer
	s := newBroker(c, opts, []MonitorInfo{{Width: 320, Height: 480, Primary: true}, {X: 320, Width: 320, Height: 480}},
		slog.New(slog.NewTextHandler(&log, nil)), newRetryOptions(nil))
	s.children = []*childProc{{writeCh: make(chan []byte, 2)}, {}}
	s.resizeMonitor(0, 400, 480)
	if !bytes.Contains(log.Bytes(), []byte("waits for the connection")) {
		t.Fatalf("expected a deferred layout, got %q", log.String())
	}
	if opts.Width != 640 || opts.Height != 480 || len(opts.Monitors) != 0 {
		t.Errorf("rejected resize left %dx%d and %d monitors", opts.Width, opts.Height, len(opts.Monitors))
	}
	if s.monitors[0].Width != 320 || len(s.children[0].writeCh) != 0 {
		t.Errorf("the window heard of a layout the session lacks, %+v", s.monitors)
	}
}

// loopbackBroker connects a broker for two 320×240 monitors to srv. Its
// children only queue what the broker sends them.
func loopbackBroker(t *testing.T, srv *rdptest.Server) *brokerState {
	t.Helper()
	return portBroker(t, srv.Port(), 0, newRetryOptions(nil))
}

// portBroker is loopbackBroker for a server on a port of 127.0.0.1, with a
// number of reconnect attempts and the options for Retry.
func portBroker(t *testing.T, port, attempts int, options retryOptions) *brokerState {
	t.Helper()
	opts := &rdp.Options{Host: "127.0.0.1", Port: port, AutoReconnect: attempts > 0, MaxReconnectAttempts: attempts, Username: "test",
		Width: 640, Height: 240, Monitors: []rdp.MonitorConfig{{Width: 320, Height: 240, Primary: true}, {X: 320, Width: 320, Height: 240}}}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	monitors := make([]MonitorInfo, len(opts.Monitors))
	for i, m := range opts.Monitors {
		monitors[i] = MonitorInfo(m)
	}
	s := newBroker(c, opts, monitors, slog.New(slog.DiscardHandler), options)
	for i := range s.children {
		s.children[i] = &childProc{writeCh: make(chan []byte, 512), dialog: dialogMail{wake: make(chan struct{}, 1)}}
	}
	s.registerBrokerCallbacks(c)
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	go s.watchEnd(c)
	t.Cleanup(s.shutdown)
	return s
}

// childGets returns the payload of the next message of one kind that the
// broker queued for a child.
func childGets(t *testing.T, s *brokerState, child int, kind byte) []byte {
	t.Helper()
	timeout := time.After(msgTimeout)
	for {
		select {
		case msg := <-s.children[child].writeCh:
			got, payload, err := ReadMsg(bytes.NewReader(msg), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got == kind {
				return payload
			}
		case <-timeout:
			t.Fatalf("child %d got no message %d", child, kind)
		}
	}
}

// expectWidths checks the widths that a connection announces and the
// size that each child then hears.
func expectWidths(t *testing.T, s *brokerState, peer *rdptest.Session, left, right int) {
	t.Helper()
	want := []rdptest.Monitor{{Width: left, Height: 240, Primary: true}, {X: left, Width: right, Height: 240}}
	if got := rdptest.ClientMonitors(peer.ConnectInitial); !slices.Equal(got, want) {
		t.Fatalf("the connection announced %+v, want %+v", got, want)
	}
	for i, w := range []int{left, right} {
		if got := childGets(t, s, i, MsgResize); !bytes.Equal(got, EncodeResize(w, 240)) {
			t.Fatalf("child %d got size % x, want %dx240", i, got, w)
		}
	}
}

// expectFrames draws a pixel at the origin of each monitor, given the
// second one's place, and checks that each child draws it at its own.
func expectFrames(t *testing.T, s *brokerState, peer *rdptest.Session, right uint16) {
	t.Helper()
	for i, x := range []uint16{0, right} {
		if _, err := peer.TLS.Write(rdptest.Frame(x, 0, 0xFF)); err != nil {
			t.Fatal(err)
		}
		if got := childGets(t, s, i, MsgBitmap); !bytes.Equal(got[:4], le16(0, 0)) {
			t.Errorf("child %d drew at % x, want its origin", i, got[:4])
		}
	}
}

// TestBrokerResizeReconnect resizes the first monitor in a session whose
// server has no display channel, so that the client reconnects with the
// new layout. Both windows then draw again at once. A layout too wide
// for a desktop is refused before that and leaves no trace.
func TestBrokerResizeReconnect(t *testing.T) {
	srv := rdptest.Listen(t)
	s := loopbackBroker(t, srv)
	expectFrames(t, s, srv.Next(t, msgTimeout), 320)
	s.mu.Lock()
	s.requestLayout([]MonitorInfo{{Width: 40000, Height: 240, Primary: true}, {X: 40000, Width: 320, Height: 240}})
	s.mu.Unlock()
	if s.pending != nil || s.deferred != nil || len(s.children[0].writeCh) != 0 {
		t.Fatalf("kept the refused layout %+v %+v", s.pending, s.deferred)
	}
	s.handleChildMessage(0, MsgChildResize, le16(360, 240))
	next := srv.Next(t, msgTimeout)
	expectWidths(t, s, next, 360, 320)
	expectFrames(t, s, next, 360)
}

// TestBrokerMonitorSize resizes the first of two monitors to sizes that
// the session changes. The child gets the changed size, and the second
// monitor starts where the first one ends. A size that comes to the
// current one requests nothing.
func TestBrokerMonitorSize(t *testing.T) {
	for _, tt := range []struct{ w, want int }{{361, 360}, {180, 200}} {
		srv := rdptest.Listen(t)
		s := loopbackBroker(t, srv)
		srv.Next(t, msgTimeout)
		s.handleChildMessage(0, MsgChildResize, EncodeResize(321, 240))
		if s.pending != nil || s.deferred != nil {
			t.Fatalf("requested the layout it has, %+v", s.pending)
		}
		s.handleChildMessage(0, MsgChildResize, EncodeResize(tt.w, 240))
		next := srv.Next(t, msgTimeout)
		expectWidths(t, s, next, tt.want, 320)
		expectFrames(t, s, next, clampU16(tt.want))
	}
}

// TestBrokerResizeWhileReconnecting resizes the second monitor while the
// client reconnects for the first one's new size. The child hears no
// size until the session has it, which the broker requests afterwards.
func TestBrokerResizeWhileReconnecting(t *testing.T) {
	srv := rdptest.Listen(t)
	s := loopbackBroker(t, srv)
	srv.Next(t, msgTimeout)
	var once sync.Once
	broker := s.client.GetOnReconnecting()
	s.client.OnReconnecting(func() {
		broker()
		once.Do(func() { s.handleChildMessage(1, MsgChildResize, le16(400, 240)) })
	})
	s.handleChildMessage(0, MsgChildResize, le16(360, 240))
	expectWidths(t, s, srv.Next(t, msgTimeout), 360, 320)
	last := srv.Next(t, msgTimeout)
	expectWidths(t, s, last, 360, 400)
	expectFrames(t, s, last, 360)
}

// TestBrokerResizeTogether resizes both monitors at once, from the two
// goroutines that read the children. The session ends with both sizes,
// in one reconnect or two.
func TestBrokerResizeTogether(t *testing.T) {
	srv := rdptest.Listen(t)
	s := loopbackBroker(t, srv)
	srv.Next(t, msgTimeout)
	var wg sync.WaitGroup
	for i, w := range []uint16{360, 400} {
		wg.Go(func() { s.handleChildMessage(i, MsgChildResize, le16(w, 240)) })
	}
	wg.Wait()
	for range 2 {
		peer := srv.Next(t, msgTimeout)
		got := rdptest.ClientMonitors(peer.ConnectInitial)
		if len(got) == 2 && got[0].Width == 360 && got[1].Width == 400 {
			for i, w := range []int{360, 400} {
				var got []byte
				for !bytes.Equal(got, EncodeResize(w, 240)) {
					got = childGets(t, s, i, MsgResize)
				}
			}
			expectFrames(t, s, peer, 360)
			return
		}
	}
	t.Error("no connection announced both sizes")
}

// TestBrokerReactivation confirms a layout on the same connection, as a
// server with a display channel does. It draws the second monitor's
// first pixel before the client reports the new desktop, so that the
// broker still routes it by the old layout. The child must then get its
// size and that pixel at its new place.
func TestBrokerReactivation(t *testing.T) {
	srv := rdptest.Listen(t)
	s := loopbackBroker(t, srv)
	peer := srv.Next(t, msgTimeout)
	expectFrames(t, s, peer, 320)
	pending := []MonitorInfo{{Width: 360, Height: 240, Primary: true}, {X: 360, Width: 280, Height: 240}}
	s.mu.Lock()
	s.pending = pending
	s.mu.Unlock()
	rdptest.Reactivate(t, peer.TLS, rdptest.Frame(360, 0, 0xFF))
	if got := childGets(t, s, 1, MsgResize); !bytes.Equal(got, EncodeResize(280, 240)) {
		t.Fatalf("the second child got size % x, want 280x240", got)
	}
	screen := childGets(t, s, 1, MsgBitmap)
	if !bytes.Equal(screen[:8], le16(0, 0, 280, 240)) || screen[8] == 0 {
		t.Errorf("the second child got a screen of % x with % x at its origin, want 280x240 and the pixel", screen[:8], screen[8:12])
	}
	expectFrames(t, s, peer, 360)
}

// TestBrokerDesktopSize checks which layout the windows have after the
// server reports a desktop, when the first of two monitors asked for a
// width of 360, and after the client could not send that request.
func TestBrokerDesktopSize(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		report  func(s *brokerState)
		width   int
		pending bool
	}{
		{"applied", func(s *brokerState) { s.resized(c, 680, 240) }, 360, false},
		{"not applied", func(s *brokerState) { s.resized(c, 640, 240) }, 320, true},
		{"another size", func(s *brokerState) { s.resized(c, 1024, 768) }, 360, false},
		{"not sent", func(s *brokerState) { s.resizeFailed(rdp.ErrNotSupported) }, 320, false},
	} {
		s := &brokerState{client: c, log: slog.New(slog.DiscardHandler),
			monitors: []MonitorInfo{{Width: 320, Height: 240}, {X: 320, Width: 320, Height: 240, Primary: true}},
			pending:  []MonitorInfo{{Width: 360, Height: 240}, {X: 360, Width: 320, Height: 240, Primary: true}},
			children: []*childProc{{writeCh: make(chan []byte, 1)}, {writeCh: make(chan []byte, 1)}}}
		tt.report(s)
		if s.monitors[0].Width != tt.width || s.monitors[1].X != tt.width || (s.pending != nil) != tt.pending {
			t.Errorf("%s: layout %+v, pending %+v, want width %d", tt.name, s.monitors, s.pending, tt.width)
		}
		if told := len(s.children[0].writeCh) == 1; told != (tt.width == 360) {
			t.Errorf("%s: the first child heard a size: %t", tt.name, told)
		}
	}
}

// TestBrokerDisconnect reads the same request a monitor sends on Right
// Ctrl+F4. The other monitor's writer runs late, after the broker has
// handled the request. It must still deliver a disconnect before EOF.
func TestBrokerDisconnect(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	var messages bytes.Buffer
	if err := WriteMsg(&messages, MsgChildDisconnect, nil); err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	child := &childProc{
		cmd: &exec.Cmd{}, stdin: writer, stdout: io.NopCloser(&messages),
		done: make(chan struct{}), writeCh: make(chan []byte, 1),
	}
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer out.Close()
	other := &childProc{stdin: out, done: make(chan struct{}), writeCh: make(chan []byte, 1)}
	defer close(other.done)
	s := newBroker(c, &rdp.Options{}, []MonitorInfo{{Primary: true}, {}}, slog.New(slog.DiscardHandler), newRetryOptions(nil))
	s.children = []*childProc{child, other}
	s.runInputReader(0)
	if err := in.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go s.runChildWriter(1)
	if kind, _, err := ReadMsg(in, nil); err != nil || kind != MsgDisconnect {
		t.Errorf("remaining monitor got message %d, %v, want disconnect", kind, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.DisconnectCause(), display.ErrDisconnectShortcut) {
		t.Errorf("broker lost the disconnect shortcut, got %v", c.DisconnectCause())
	}
}

// clipBitmapToMonitor returns the clipped bitmap the broker actually
// queues on a monitor's pipe, including its local coordinates.
func clipBitmapToMonitor(rect bitmapRect, mon MonitorInfo) (bitmapRect, bool) {
	child := &childProc{writeCh: make(chan []byte, 1)}
	child.queueBitmap(mon, rect)
	select {
	case data := <-child.writeCh:
		if len(data) < bitmapHeader || data[4] != MsgBitmap {
			return bitmapRect{}, false
		}
		x, y, w, h, rgba := DecodeBitmap(data[5:])
		return bitmapRect{X: int(x), Y: int(y), Width: int(w), Height: int(h), Data: rgba}, true
	default:
		return bitmapRect{}, false
	}
}

// TestClipBitmapToMonitor checks how rectangles clip to a monitor and
// move to its coordinates.
func TestClipBitmapToMonitor(t *testing.T) {
	// Helper to make pixel data of a given size (w*h*4 bytes).
	makePixels := func(w, h int) []byte {
		data := make([]byte, w*h*4)
		for i := range data {
			data[i] = byte(i % 256)
		}
		return data
	}

	tests := []struct {
		name   string
		rect   bitmapRect
		mon    MonitorInfo
		wantOK bool
		wantX  int
		wantY  int
		wantW  int
		wantH  int
	}{
		{
			name:   "fully inside",
			rect:   bitmapRect{X: 100, Y: 100, Width: 50, Height: 50, Data: makePixels(50, 50)},
			mon:    MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080},
			wantOK: true,
			wantX:  100, wantY: 100, wantW: 50, wantH: 50,
		},
		{
			name:   "fully outside right",
			rect:   bitmapRect{X: 2000, Y: 0, Width: 100, Height: 100, Data: makePixels(100, 100)},
			mon:    MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080},
			wantOK: false,
		},
		{
			name:   "fully outside left",
			rect:   bitmapRect{X: 0, Y: 0, Width: 100, Height: 100, Data: makePixels(100, 100)},
			mon:    MonitorInfo{X: 1920, Y: 0, Width: 1920, Height: 1080},
			wantOK: false,
		},
		{
			name:   "partial overlap right edge",
			rect:   bitmapRect{X: 1900, Y: 0, Width: 40, Height: 10, Data: makePixels(40, 10)},
			mon:    MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080},
			wantOK: true,
			wantX:  1900, wantY: 0, wantW: 20, wantH: 10,
		},
		{
			name:   "on second monitor",
			rect:   bitmapRect{X: 1920, Y: 0, Width: 100, Height: 100, Data: makePixels(100, 100)},
			mon:    MonitorInfo{X: 1920, Y: 0, Width: 1920, Height: 1080},
			wantOK: true,
			wantX:  0, wantY: 0, wantW: 100, wantH: 100,
		},
		{
			name:   "spans both monitors",
			rect:   bitmapRect{X: 1910, Y: 500, Width: 20, Height: 10, Data: makePixels(20, 10)},
			mon:    MonitorInfo{X: 1920, Y: 0, Width: 1920, Height: 1080},
			wantOK: true,
			wantX:  0, wantY: 500, wantW: 10, wantH: 10,
		},
		{
			name:   "exact monitor bounds",
			rect:   bitmapRect{X: 0, Y: 0, Width: 1920, Height: 1080, Data: makePixels(1920, 1080)},
			mon:    MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080},
			wantOK: true,
			wantX:  0, wantY: 0, wantW: 1920, wantH: 1080,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clipped, ok := clipBitmapToMonitor(tt.rect, tt.mon)
			if ok != tt.wantOK {
				t.Fatalf("ok: got %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if clipped.X != tt.wantX || clipped.Y != tt.wantY ||
				clipped.Width != tt.wantW || clipped.Height != tt.wantH {
				t.Errorf("rect: got (%d,%d,%d,%d), want (%d,%d,%d,%d)",
					clipped.X, clipped.Y, clipped.Width, clipped.Height,
					tt.wantX, tt.wantY, tt.wantW, tt.wantH)
			}
			expectedDataLen := tt.wantW * tt.wantH * 4
			if len(clipped.Data) != expectedDataLen {
				t.Errorf("data len: got %d, want %d", len(clipped.Data), expectedDataLen)
			}
		})
	}
}

// TestClipBitmapPixelData checks the pixels of a rectangle clipped on
// both sides.
func TestClipBitmapPixelData(t *testing.T) {
	// 4x2 bitmap with distinct pixel values.
	// Row 0: [R0,R1,R2,R3], Row 1: [R4,R5,R6,R7]
	data := make([]byte, 4*2*4)
	for i := range 8 {
		off := i * 4
		data[off] = byte(i)   // R
		data[off+1] = byte(i) // G
		data[off+2] = byte(i) // B
		data[off+3] = 0xFF    // A
	}

	// Bitmap at global X=0, monitor at X=2 with W=2 → clips to rightmost 2 columns.
	rect := bitmapRect{X: 0, Y: 0, Width: 4, Height: 2, Data: data}
	mon := MonitorInfo{X: 2, Y: 0, Width: 2, Height: 2}

	clipped, ok := clipBitmapToMonitor(rect, mon)
	if !ok {
		t.Fatal("expected intersection")
	}
	if clipped.Width != 2 || clipped.Height != 2 {
		t.Fatalf("size: %dx%d", clipped.Width, clipped.Height)
	}

	// Should contain pixels [2,3] from row 0 and [6,7] from row 1.
	expected := []byte{
		2, 2, 2, 0xFF, 3, 3, 3, 0xFF, // row 0
		6, 6, 6, 0xFF, 7, 7, 7, 0xFF, // row 1
	}
	if !bytes.Equal(clipped.Data, expected) {
		t.Errorf("pixel data mismatch:\n  got:  %v\n  want: %v", clipped.Data, expected)
	}
}

// TestChildCommand checks that a monitor's viewer logs to the CLI's log
// file as the same open file: a line it writes between two of the CLI's
// stays between them instead of being overwritten.
func TestChildCommand(t *testing.T) {
	name := filepath.Join(t.TempDir(), "s.log")
	cli, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cli.Close(); err != nil {
			t.Error(err)
		}
	}()
	cmd := childCommand("viewer", slog.New(slog.DiscardHandler), cli)
	if !slices.Contains(cmd.Env, "GOPHER_RDP_CHILD=1") || !slices.Contains(cmd.Env, "GOPHER_RDP_LOG_LEVEL=off") {
		t.Errorf("child environment lacks its settings: %q", cmd.Env[len(cmd.Env)-2:])
	}
	for _, line := range []struct {
		w    io.Writer
		text string
	}{{cli, "cli 1\n"}, {cmd.Stderr, "child\n"}, {cli, "cli 2\n"}} {
		if _, err := io.WriteString(line.w, line.text); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(name); err != nil || string(data) != "cli 1\nchild\ncli 2\n" {
		t.Errorf("log file %q, %v; want the three lines in order", data, err)
	}
	if cmd := childCommand("viewer", slog.New(slog.DiscardHandler), nil); cmd.Stderr != os.Stderr {
		t.Errorf("without a log file, the child logs to %v", cmd.Stderr)
	}
}

// TestSendToPrimary sends what must happen once, the remote clipboard's
// text and audio, to the primary monitor's window only, here the second.
func TestSendToPrimary(t *testing.T) {
	children := []*childProc{{writeCh: make(chan []byte, 2)}, {writeCh: make(chan []byte, 2)}}
	s := brokerState{monitors: []MonitorInfo{{}, {Primary: true}}, children: children}
	s.sendToPrimary(MsgClipboard, []byte("copied"))
	s.sendToPrimary(MsgAudio, []byte{1})
	if len(children[0].writeCh) != 0 || len(children[1].writeCh) != 2 {
		t.Fatalf("queued %d messages for the other window and %d for the primary, want 0 and 2",
			len(children[0].writeCh), len(children[1].writeCh))
	}
	if kind, payload, err := ReadMsg(bytes.NewReader(<-children[1].writeCh), nil); err != nil ||
		kind != MsgClipboard || string(payload) != "copied" {
		t.Errorf("the primary window's first message is %d %q, %v, want the clipboard text", kind, payload, err)
	}
}

// TestBrokerResendsLocks runs the client's reconnected callback: the
// broker asks every window for its lock keys, since the new connection
// turned them off, and still runs the callback set before it.
func TestBrokerResendsLocks(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	earlier := 0
	c.OnReconnected(func() { earlier++ })
	children := []*childProc{{writeCh: make(chan []byte, 1)}, {writeCh: make(chan []byte, 1)}}
	s := newBroker(c, &rdp.Options{}, []MonitorInfo{{Primary: true}, {}}, slog.New(slog.DiscardHandler), newRetryOptions(nil))
	s.children = children
	s.registerBrokerCallbacks(c)
	c.GetOnReconnected()()
	if earlier != 1 {
		t.Errorf("the earlier callback ran %d times, want once", earlier)
	}
	for i, child := range children {
		if len(child.writeCh) != 1 {
			t.Fatalf("window %d has %d messages queued, want 1", i, len(child.writeCh))
		}
		if kind, payload, err := ReadMsg(bytes.NewReader(<-child.writeCh), nil); err != nil ||
			kind != MsgResendLocks || len(payload) != 0 {
			t.Errorf("window %d got message %d %x, %v, want an empty resend", i, kind, payload, err)
		}
	}
}
