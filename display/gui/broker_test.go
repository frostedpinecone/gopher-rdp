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
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// TestBrokerResizeDuringDisconnect checks that a rejected proposal cannot
// rewrite the client's active desktop or the next connection's monitors.
func TestBrokerResizeDuringDisconnect(t *testing.T) {
	opts := &rdp.Options{Host: "session.test", Width: 640, Height: 480}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var log bytes.Buffer
	s := brokerState{
		client: c, opts: opts, log: slog.New(slog.NewTextHandler(&log, nil)),
		monitors: []MonitorInfo{{Width: 320, Height: 480, Primary: true}, {X: 320, Width: 320, Height: 480}},
		children: []*childProc{{writeCh: make(chan []byte, 1)}, {}},
	}
	s.resizeMonitor(0, 400, 480)
	if !bytes.Contains(log.Bytes(), []byte("ResizeMulti failed")) {
		t.Fatalf("expected a rejected layout, got %q", log.String())
	}
	if opts.Width != 640 || opts.Height != 480 || len(opts.Monitors) != 0 {
		t.Errorf("rejected resize left %dx%d and %d monitors", opts.Width, opts.Height, len(opts.Monitors))
	}
	if s.resizing || s.resizingIdx != -1 {
		t.Errorf("broker still waiting for a repaint of rejected monitor %d", s.resizingIdx)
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
	s := brokerState{
		client: c, log: slog.New(slog.DiscardHandler),
		monitors: []MonitorInfo{{Primary: true}, {}}, children: []*childProc{child, other},
	}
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
	s := brokerState{client: c, log: slog.New(slog.DiscardHandler),
		monitors: []MonitorInfo{{Primary: true}, {}}, children: children}
	s.registerBrokerCallbacks()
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
