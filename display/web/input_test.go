package web

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/audin"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// inputRecorder captures browser events at the RDP boundary.
type inputRecorder struct {
	inputClient
	key         uint16
	pressed     bool
	extended    bool
	x, y, delta int
	horizontal  bool
	wheels      int
	format      audin.AudioFormat
	recording   bool
	packets     [][]byte
	texts       []string
	images      [][]byte
	waitAcks    int
	waitAckFn   func(time.Duration) error
	errClip     error
	layouts     [][]disp.MonitorLayout
	errResize   error
	refreshes   []MonitorRect
	pauses      int
	locks       []rdp.LockKeys
	mouseX      []string
	errMouseX   error
	errWheel    error
}

// SendLockKeys records the lock keys.
func (r *inputRecorder) SendLockKeys(keys rdp.LockKeys) error {
	r.locks = append(r.locks, keys)
	return nil
}

// SendMouseX records a back or forward button event, or fails with
// errMouseX.
func (r *inputRecorder) SendMouseX(x, y int, flags uint16) error {
	if r.errMouseX != nil {
		return r.errMouseX
	}
	r.mouseX = append(r.mouseX, fmt.Sprintf("%d,%d %04x", x, y, flags))
	return nil
}

// SendPause counts the Pause key's sequences.
func (r *inputRecorder) SendPause() error {
	r.pauses++
	return nil
}

// SendKeyboardExtended records the scancode and both keyboard flags.
func (r *inputRecorder) SendKeyboardExtended(key uint16, pressed, extended bool) error {
	r.key, r.pressed, r.extended = key, pressed, extended
	return nil
}

// SendMouseWheel records the translated pointer and signed wheel delta.
func (r *inputRecorder) SendMouseWheel(x, y, delta int, horizontal bool) error {
	if r.errWheel != nil {
		return r.errWheel
	}
	r.x, r.y, r.delta, r.horizontal = x, y, delta, horizontal
	r.wheels++
	return nil
}

// AudioInputFormat returns the simulated server recording state.
func (r *inputRecorder) AudioInputFormat() (audin.AudioFormat, bool) {
	return r.format, r.recording
}

// SendAudioInput records a copy of every forwarded packet.
func (r *inputRecorder) SendAudioInput(pcm []byte) error {
	r.packets = append(r.packets, bytes.Clone(pcm))
	return nil
}

// SetClipboard records text sent from the browser clipboard.
func (r *inputRecorder) SetClipboard(text string) error {
	if r.errClip != nil {
		return r.errClip
	}
	r.texts = append(r.texts, text)
	return nil
}

// SetClipboardImage retains the slice until a later paste, like CLIPRDR.
func (r *inputRecorder) SetClipboardImage(data []byte) error {
	if r.errClip != nil {
		return r.errClip
	}
	r.images = append(r.images, data)
	return nil
}

// WaitClipboardAck records format-list ack waits and runs any test hook.
func (r *inputRecorder) WaitClipboardAck(timeout time.Duration) error {
	r.waitAcks++
	if r.waitAckFn != nil {
		return r.waitAckFn(timeout)
	}
	return nil
}

// ResizeMulti records each attempted change, including rejected layouts.
func (r *inputRecorder) ResizeMulti(layout []disp.MonitorLayout) error {
	r.layouts = append(r.layouts, slices.Clone(layout))
	return r.errResize
}

// RefreshRect records the virtual desktop area requested after resizing.
func (r *inputRecorder) RefreshRect(x, y, width, height int) error {
	r.refreshes = append(r.refreshes, MonitorRect{X: x, Y: y, Width: width, Height: height})
	return nil
}

// TestViewerInput checks extended keys, signed wheel motion and offsets.
func TestViewerInput(t *testing.T) {
	rects := []MonitorRect{{Width: 800, Height: 600}, {X: 800, Y: 40, Width: 800, Height: 560}}
	d := &Dispatcher{active: desktopLayout{rects: rects}, desktop: image.Pt(1600, 600)}
	for _, s := range []*monitorSession{{}, {dispatcher: d, index: 1}} {
		var r inputRecorder
		if err := s.handleInput(&r, []byte{1, 0x4d, 0, 0, 1}); err != nil {
			t.Fatal(err)
		}
		if r.key != 0x4d || !r.pressed || !r.extended {
			t.Fatalf("right arrow got code %x pressed %t extended %t", r.key, r.pressed, r.extended)
		}
		if err := s.handleInput(&r, []byte{1, 0x20, 0, 0, 0x80}); err != nil {
			t.Fatal(err)
		}
		if r.key != 0x20 || r.pressed || r.extended {
			t.Fatalf("release got code %x pressed %t extended %t", r.key, r.pressed, r.extended)
		}
		// Pause arrives as the protocol sends it, Ctrl with EXTENDED1; its
		// release sends nothing.
		for _, pause := range [][]byte{{1, 0x1d, 0, 0x00, 0x02}, {1, 0x1d, 0, 0x00, 0x82}} {
			if err := s.handleInput(&r, pause); err != nil {
				t.Fatal(err)
			}
		}
		if r.pauses != 1 || r.key != 0x20 {
			t.Fatalf("Pause sent %d sequences and key %x, want one sequence and no key", r.pauses, r.key)
		}
		// The page sends the lock keys as a Synchronize event's toggle
		// flags; a message without them sends nothing.
		for _, msg := range [][]byte{{0x08, 0x05}, {0x08}} {
			if err := s.handleInput(&r, msg); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(r.locks, []rdp.LockKeys{rdp.ScrollLock | rdp.CapsLock}) {
			t.Fatalf("lock keys went out as %v, want Scroll Lock and Caps Lock once", r.locks)
		}
		wheel := []byte{3, 5, 0, 10, 0, 0x88, 0xff, 1}
		if err := s.handleInput(&r, wheel); err != nil {
			t.Fatal(err)
		}
		mon := rects[s.index]
		if r.x != 5+mon.X || r.y != 10+mon.Y || r.delta != -120 || !r.horizontal {
			t.Fatalf("wheel got (%d,%d) delta %d horizontal %t", r.x, r.y, r.delta, r.horizontal)
		}
		if err := s.handleInput(&r, wheel[:7]); err != nil || r.wheels != 1 {
			t.Fatalf("partial wheel packet produced %d total events, err %v", r.wheels, err)
		}
		// The back button pressed at (5, 10) in the monitor.
		back := []byte{0x0A, 5, 0, 10, 0, 0x01, 0x80}
		if err := s.handleInput(&r, back); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%d,%d 8001", 5+mon.X, 10+mon.Y); !slices.Equal(r.mouseX, []string{want}) {
			t.Fatalf("the back button went out as %q, want %q", r.mouseX, want)
		}
	}
}

// TestPointerNotSupported sends the back button and a horizontal wheel
// turn to a server that supports neither: the session drops them without
// an error, and reports other failures.
func TestPointerNotSupported(t *testing.T) {
	var s monitorSession
	messages := map[string][]byte{
		"the back button":   {0x0A, 5, 0, 10, 0, 0x01, 0x80},
		"a horizontal turn": {0x03, 5, 0, 10, 0, 0x88, 0xff, 1},
	}
	r := inputRecorder{errMouseX: rdp.ErrNotSupported, errWheel: rdp.ErrNotSupported}
	for name, msg := range messages {
		if err := s.handleInput(&r, msg); err != nil {
			t.Errorf("a server without %s made it fail: %v", name, err)
		}
	}
	r.errMouseX, r.errWheel = io.ErrClosedPipe, io.ErrClosedPipe
	for name, msg := range messages {
		if err := s.handleInput(&r, msg); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("a failed send of %s returned %v", name, err)
		}
	}
}

// TestClipboardImageOwnership overwrites the WebSocket read buffer before
// checking the image retained for a later remote paste.
func TestClipboardImageOwnership(t *testing.T) {
	s := &monitorSession{}
	var r inputRecorder
	packet := []byte{9, 0x89, 'P', 'N', 'G'}
	if err := s.handleInput(&r, packet); err != nil {
		t.Fatal(err)
	}
	clear(packet)
	if len(r.images) != 1 || !bytes.Equal(r.images[0], []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("retained image got %x", r.images)
	}
	s.dispatcher = &Dispatcher{}
	if err := s.handleInput(&r, []byte{9, 1}); err != nil || len(r.images) != 1 {
		t.Fatalf("monitor forwarded a standalone clipboard image, got %x, err %v", r.images, err)
	}
}

// TestClipboardPasteWaitsForAck verifies that a clipboard announcement
// holds the following Ctrl+V keystroke until WaitClipboardAck returns.
func TestClipboardPasteWaitsForAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := &monitorSession{}
		r := &inputRecorder{
			waitAckFn: func(timeout time.Duration) error {
				select {
				case <-release:
					return nil
				case <-time.After(timeout):
					return errors.New("timeout")
				}
			},
		}

		done := make(chan error, 1)
		go func() {
			if err := s.handleInput(r, append([]byte{0x05}, "hello"...)); err != nil {
				done <- err
				return
			}
			done <- s.handleInput(r, []byte{0x01, 0x2F, 0x00, 0x00, 0x00})
		}()
		synctest.Wait()
		if r.key != 0 {
			t.Fatalf("KeyV %x went out while WaitClipboardAck was blocked", r.key)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.texts, []string{"hello"}) || r.key != 0x2F || !r.pressed || r.waitAcks != 1 {
			t.Fatalf("texts=%q key=%x pressed=%t waits=%d", r.texts, r.key, r.pressed, r.waitAcks)
		}
		// A pasted image waits the same way.
		if err := s.handleInput(r, []byte{0x09, 0x89, 'P', 'N', 'G'}); err != nil {
			t.Fatal(err)
		}
		if len(r.images) != 1 || r.waitAcks != 2 {
			t.Fatalf("the image paste set %d images and waited %d times in all, want 1 and 2", len(r.images), r.waitAcks)
		}
	})
}

// TestMicrophonePackets checks matching, converted and malformed messages
// at the call that would stop the client's silence fill.
func TestMicrophonePackets(t *testing.T) {
	s := &monitorSession{}
	r := &inputRecorder{
		format:    audin.AudioFormat{Channels: 2, SamplesPerSec: 48000, BitsPerSample: 16},
		recording: true,
	}
	packet := []byte{7, 0x80, 0xbb, 0, 0, 2, 0, 0, 64, 0, 0}
	if err := s.handleInput(r, packet); err != nil || len(r.packets) != 1 || !bytes.Equal(r.packets[0], packet[7:]) {
		t.Fatalf("matching packet got %x, err %v", r.packets, err)
	}
	for i := range packet {
		if err := s.handleInput(r, packet[:i]); err != nil || len(r.packets) != 1 {
			t.Fatalf("truncated at %d bytes, got %x, err %v", i, r.packets, err)
		}
	}
	r.format.Channels, r.format.BitsPerSample = 1, 8
	if err := s.handleInput(r, packet); err != nil || len(r.packets) != 2 || !bytes.Equal(r.packets[1], []byte{160}) {
		t.Fatalf("converted packet got %x, err %v", r.packets, err)
	}
	r.recording = false
	if err := s.handleInput(r, packet); err != nil || len(r.packets) != 2 {
		t.Fatalf("inactive microphone got %x, err %v", r.packets, err)
	}
}

// TestMonitorResize checks relative layout coordinates and the last
// accepted layout after a remote failure. A size that comes to the
// current one requests nothing, and nothing is redrawn before the
// server confirms a layout.
func TestMonitorResize(t *testing.T) {
	d := &Dispatcher{monitors: []MonitorRect{{}, {Primary: true}}}
	s := &monitorSession{dispatcher: d, index: 1}
	r := &inputRecorder{}
	if err := s.handleInput(r, []byte{4, 0x20, 3, 0x58, 2}); err != nil {
		t.Fatal(err)
	}
	want := []disp.MonitorLayout{
		{Left: -800, Width: 800, Height: 600},
		{Flags: disp.MonitorLayoutPrimary, Width: 800, Height: 600},
	}
	if len(r.layouts) != 1 || !slices.Equal(r.layouts[0], want) {
		t.Fatalf("initial layout got %+v, want %+v", r.layouts, want)
	}
	before := d.Monitors()
	for _, width := range []int{800, 801} {
		if err := s.resizeDesktop(r, width, 600); err != nil || len(r.layouts) != 1 {
			t.Fatalf("width %d requested the current layout again, %d attempts, err %v", width, len(r.layouts), err)
		}
	}
	s.index = 0
	r.errResize = errors.New("resize rejected")
	if err := s.resizeDesktop(r, 640, 480); !errors.Is(err, r.errResize) || len(r.layouts) != 2 {
		t.Fatalf("failed resize attempts %d, err %v", len(r.layouts), err)
	}
	if !slices.Equal(d.Monitors(), before) || len(r.refreshes) != 0 {
		t.Fatalf("rejected resize changed monitors to %+v or refreshed %+v", d.Monitors(), r.refreshes)
	}
}

// TestConfirmDesktop starts from two tabs of 320×240 and 400×300, the
// second on the primary monitor, whose first tab asks for 360×240. The
// tabs keep their places until the server confirms a desktop, and then
// follow what it has of the layout. A pointer far to the right in each
// tab shows its last column, and one far down its last row.
func TestConfirmDesktop(t *testing.T) {
	for _, tt := range []struct {
		name string
		w, h int // the confirmed desktop; 0 for none
		want [2]MonitorRect
	}{
		{"pending", 0, 0, [2]MonitorRect{{Width: 320, Height: 240}, {X: 320, Width: 400, Height: 300}}},
		{"applied", 760, 300, [2]MonitorRect{{Width: 360, Height: 240}, {X: 360, Width: 400, Height: 300}}},
		{"not applied", 720, 300, [2]MonitorRect{{Width: 320, Height: 240}, {X: 320, Width: 400, Height: 300}}},
		{"smaller", 640, 200, [2]MonitorRect{{Width: 360, Height: 200}, {X: 360, Width: 280, Height: 200}}},
		{"larger", 1024, 768, [2]MonitorRect{{Width: 360, Height: 240}, {X: 360, Width: 400, Height: 300}}},
		{"without the second monitor", 360, 240, [2]MonitorRect{{Width: 360, Height: 240}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDispatcher(&rdp.Options{}, []MonitorRect{{Width: 320, Height: 240}, {Width: 400, Height: 300, Primary: true}},
				slog.New(slog.DiscardHandler), rdp.KeyboardScancode, nil)
			var r inputRecorder
			s := &monitorSession{dispatcher: d}
			if err := s.resizeDesktop(&r, 320, 240); err != nil {
				t.Fatal(err)
			}
			d.confirmDesktop(720, 300)
			if err := s.resizeDesktop(&r, 360, 240); err != nil {
				t.Fatal(err)
			}
			if tt.w > 0 {
				d.confirmDesktop(tt.w, tt.h)
			}
			for i, want := range tt.want {
				got := d.visible(i)
				if got.X != want.X || got.Width != want.Width || got.Height != want.Height {
					t.Errorf("monitor %d shows %+v, want %+v", i, got, want)
				}
				r.wheels = 0
				s.index = i
				if err := s.handleInput(&r, []byte{3, 0xff, 0x7f, 0xff, 0x7f, 1, 0, 0}); err != nil {
					t.Fatal(err)
				}
				if want.Width == 0 {
					if r.wheels != 0 {
						t.Errorf("a wheel turn on monitor %d, outside the desktop, arrived at (%d,%d)", i, r.x, r.y)
					}
					continue
				}
				if x, y := want.X+want.Width-1, want.Height-1; r.wheels != 1 || r.x != x || r.y != y {
					t.Errorf("a wheel turn beyond monitor %d arrived at (%d,%d), want (%d,%d)", i, r.x, r.y, x, y)
				}
			}
		})
	}
}

// TestDesktopLayout checks that each monitor starts where the one before
// it ends, at the sizes that the session can use, and that a desktop
// beyond 16 bits is refused.
func TestDesktopLayout(t *testing.T) {
	d := &Dispatcher{monitors: []MonitorRect{{Width: 641, Height: 600}, {Primary: true}, {Width: 180, Height: 150}}}
	layout, err := d.monitorLayout(1, 9001, 480)
	if err != nil {
		t.Fatal(err)
	}
	want := []rdp.MonitorConfig{
		{X: -640, Width: 640, Height: 600},
		{Primary: true, Width: 8192, Height: 480},
		{X: 8192, Width: 200, Height: 200},
	}
	rects := []MonitorRect{
		{Width: 640, Height: 600}, {X: 640, Width: 8192, Height: 480, Primary: true}, {X: 8832, Width: 200, Height: 200},
	}
	if layout.width != 9032 || layout.height != 600 || !slices.Equal(layout.configs(), want) || !slices.Equal(layout.rects, rects) {
		t.Fatalf("desktop %dx%d, monitors %+v, rects %+v", layout.width, layout.height, layout.configs(), layout.rects)
	}
	// Seven monitors of 8192 pixels and one of 8190 make 65534, the
	// widest desktop of even widths. Eight of 8192 do not fit.
	d.monitors = slices.Repeat([]MonitorRect{{Width: 8192, Height: 600}}, 8)
	if layout, err := d.monitorLayout(0, 8190, 600); err != nil || layout.width != 65534 {
		t.Fatalf("desktop width %d, %v, want 65534", layout.width, err)
	}
	if _, err := d.monitorLayout(0, 8192, 600); err == nil {
		t.Fatal("accepted a desktop 65536 pixels wide")
	}
}
