//go:build gui

package gui

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/hajimehoshi/ebiten/v2"
)

// inputRecorder records the input a viewer or the broker sends, one
// line per event.
type inputRecorder struct {
	mu     sync.Mutex
	events []string
}

// addf records an event.
func (r *inputRecorder) addf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, fmt.Sprintf(format, args...))
}

// recorded returns the events so far.
func (r *inputRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// key records a scancode event.
func (r *inputRecorder) key(scancode uint16, pressed, extended bool) {
	ev := fmt.Sprintf("key %02x %s", scancode, map[bool]string{true: "down", false: "up"}[pressed])
	if extended {
		ev += " extended"
	}
	r.addf("%s", ev)
}

// pause records the Pause key.
func (r *inputRecorder) pause() { r.addf("pause") }

// lockKeys records the toggle flags of the lock keys that are on.
func (r *inputRecorder) lockKeys(k rdp.LockKeys) { r.addf("locks %02x", byte(k)) }

// unicode records a Unicode event.
func (r *inputRecorder) unicode(unit uint16, pressed bool) {
	r.addf("unicode %04x %s", unit, map[bool]string{true: "down", false: "up"}[pressed])
}

// mouse records a pointer event.
func (r *inputRecorder) mouse(x, y int, flags uint16) { r.addf("mouse %d,%d %04x", x, y, flags) }

// mouseX records a back or forward button event.
func (r *inputRecorder) mouseX(x, y int, flags uint16) { r.addf("mousex %d,%d %04x", x, y, flags) }

// wheel records a wheel event.
func (r *inputRecorder) wheel(x, y, steps int, horizontal bool) {
	r.addf("wheel %d,%d %d horizontal=%v", x, y, steps, horizontal)
}

// resize records a resize request.
func (r *inputRecorder) resize(width, height int) { r.addf("resize %dx%d", width, height) }

// TestSendChars checks that characters go as UTF-16 units, each pressed
// and released, with a surrogate pair for one outside the Basic
// Multilingual Plane.
func TestSendChars(t *testing.T) {
	var r inputRecorder
	sendChars(&r, []rune("a\u00e9\U0001F600"))
	want := []string{
		"unicode 0061 down", "unicode 0061 up",
		"unicode 00e9 down", "unicode 00e9 up",
		"unicode d83d down", "unicode d83d up",
		"unicode de00 down", "unicode de00 up",
	}
	if !slices.Equal(r.events, want) {
		t.Errorf("events %q, want %q", r.events, want)
	}
}

// TestKeyRepeats checks on which ticks a held key repeats: every second
// tick after 30.
func TestKeyRepeats(t *testing.T) {
	var got []int
	for ticks := range 37 {
		if keyRepeats(ticks) {
			got = append(got, ticks)
		}
	}
	if want := []int{32, 34, 36}; !slices.Equal(got, want) {
		t.Errorf("presses on ticks %v, want %v", got, want)
	}
}

// TestWheelSteps feeds wheel offsets one by one and checks the steps
// each makes: whole steps go at once and fractions wait until they add
// up to one, even ten tenths, which floating point adds to just under;
// an offset the other way drops what was left over.
func TestWheelSteps(t *testing.T) {
	var rest float64
	for i, tt := range []struct {
		offset float64
		want   int
	}{
		{5, 5}, {2.75, 2}, {0.25, 1}, {-3, -3},
		{0.1, 0}, {0.1, 0}, {0.1, 0}, {0.1, 0}, {0.1, 0},
		{0.1, 0}, {0.1, 0}, {0.1, 0}, {0.1, 0}, {0.1, 1},
		{0.6, 0}, {-0.6, 0}, {-0.6, -1}, {0, 0}, {-0.8, -1},
	} {
		if got := wheelSteps(&rest, tt.offset); got != tt.want {
			t.Errorf("offset %d, %v, made %d steps, want %d", i, tt.offset, got, tt.want)
		}
	}
}

// TestForwardInput checks how the broker moves a child window's input
// to the virtual desktop. Positions left of or above the window, which a
// drag sends, stay negative instead of wrapping to the far edge.
func TestForwardInput(t *testing.T) {
	for _, tt := range []struct {
		kind    byte
		payload []byte
		want    string
	}{
		{MsgMouse, le16(0xFFEC, 0xFFF6, 0x0800), "mouse 1900,-10 0800"},
		{MsgMouse, le16(100, 50, 0x9000), "mouse 2020,50 9000"},
		{MsgWheel, append(le16(0xFFFE, 5, 0xFFFD), 1), "wheel 1918,5 -3 horizontal=true"},
		{MsgUnicodeInput, le16(0xD83D, 0x8000), "unicode d83d up"},
		{MsgKeyboard, le16(0x56, 0x0000), "key 56 down"},
		{MsgKeyboard, le16(0x1D, 0x0100), "key 1d down extended"},
		{MsgKeyboard, le16(0x1D, 0x0200), "pause"},
		{MsgLockKeys, []byte{0x06}, "locks 06"},
		{MsgMouseX, le16(0xFFFE, 7, 0x8002), "mousex 1918,7 8002"},
	} {
		var r inputRecorder
		if !forwardInput(&r, tt.kind, tt.payload, 1920, 0) {
			t.Fatalf("message %d not taken as input", tt.kind)
		}
		if got := r.recorded(); len(got) != 1 || got[0] != tt.want {
			t.Errorf("message %d %x forwarded as %q, want %q", tt.kind, tt.payload, got, tt.want)
		}
	}
	var r inputRecorder
	// Pause has no release of its own: the press sends its whole sequence.
	if !forwardInput(&r, MsgKeyboard, le16(0x1D, 0x8200), 0, 0) {
		t.Error("the Pause release was not taken as input")
	}
	for _, kind := range []byte{MsgKeyboard, MsgMouse, MsgMouseX, MsgWheel, MsgUnicodeInput} {
		if !forwardInput(&r, kind, []byte{1, 2, 3}, 0, 0) {
			t.Errorf("short message %d not taken as input", kind)
		}
	}
	if !forwardInput(&r, MsgLockKeys, nil, 0, 0) {
		t.Error("empty lock keys message not taken as input")
	}
	if forwardInput(&r, MsgChildResize, le16(800, 600), 0, 0) {
		t.Error("resize taken as input")
	}
	if got := r.recorded(); len(got) != 0 {
		t.Errorf("short or other messages forwarded: %q", got)
	}
}

// TestResizeWatch checks the debounce of window resizes: the first size
// is only recorded, even off the session's by a pixel, a new one is
// requested after 200 ms, a newer one replaces it, and a size that
// rounds to the pending one leaves its timer alone.
func TestResizeWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r inputRecorder
		var w resizeWatch
		w.layout(641, 400, 2, 1280, 800, &r) // the first size
		time.Sleep(2 * resizeDebounce)
		synctest.Wait()
		if got := r.recorded(); len(got) != 0 {
			t.Fatalf("the first size requested %q", got)
		}
		w.layout(700, 400, 2, 1280, 800, &r)
		time.Sleep(resizeDebounce - time.Millisecond)
		w.layout(720, 400, 2, 1280, 800, &r) // replaces the pending request
		time.Sleep(resizeDebounce / 2)
		w.layout(720.2, 400, 2, 1280, 800, &r) // still 1440 pixels
		time.Sleep(resizeDebounce/2 - time.Millisecond)
		synctest.Wait()
		if got := r.recorded(); len(got) != 0 {
			t.Fatalf("requested %q before the debounce", got)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if got, want := r.recorded(), []string{"resize 1440x800"}; !slices.Equal(got, want) {
			t.Fatalf("requested %q, want %q", got, want)
		}
	})
}

// TestResizeWatchReturn follows a window that goes back to an earlier
// size. Each step holds a window size for a while, in a session that
// still has size cur; every window starts at 640×400.
func TestResizeWatchReturn(t *testing.T) {
	const hold = 2 * resizeDebounce
	type step struct {
		width float64
		cur   int
		hold  time.Duration
	}
	for _, tt := range []struct {
		name  string
		steps []step
		want  []string
	}{
		{"before the request", []step{{800, 640, 0}, {640, 640, hold}}, nil},
		{"then the same change again", []step{{800, 640, 0}, {640, 640, hold}, {800, 640, hold}},
			[]string{"resize 800x400"}},
		{"after a confirmed resize", []step{{800, 640, hold}, {640, 800, hold}, {800, 640, hold}},
			[]string{"resize 800x400", "resize 640x400", "resize 800x400"}},
		{"before the session answers", []step{{800, 640, hold}, {640, 640, hold}},
			[]string{"resize 800x400", "resize 640x400"}},
		{"with an answer due and another size pending", []step{{800, 640, hold}, {700, 640, 0}, {640, 640, hold}},
			[]string{"resize 800x400", "resize 640x400"}},
		{"to a width the session rounded", []step{{801, 640, hold}, {900, 800, 0}, {800, 800, hold}},
			[]string{"resize 801x400"}},
		{"after it was minimized", []step{{800, 640, 0}, {0, 640, hold}, {800, 800, hold}},
			[]string{"resize 800x400"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var r inputRecorder
				var w resizeWatch
				w.layout(640, 400, 1, 640, 400, &r)
				for _, s := range tt.steps {
					w.layout(s.width, 400, 1, s.cur, 400, &r)
					time.Sleep(s.hold)
					synctest.Wait()
				}
				if got := r.recorded(); !slices.Equal(got, tt.want) {
					t.Errorf("requested %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// TestResizeWatchScale moves a window between displays of different
// scales. The session follows the window's physical size, so it changes
// with the scale alone, once for each change, and stays when the logical
// size makes up for the scale.
func TestResizeWatchScale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var r inputRecorder
		var w resizeWatch
		curW, curH := 640, 400
		for _, s := range []struct {
			width, height, scale float64
			want                 image.Point // the request; zero for none
		}{
			{640, 400, 1, image.Point{}}, // the first size
			{640, 400, 2, image.Pt(1280, 800)},
			{1280, 800, 1, image.Point{}},
			{640, 400, 2, image.Point{}},
			{640, 400, 1.25, image.Pt(800, 500)},
			{640, 400, 1, image.Pt(640, 400)},
		} {
			before := len(r.recorded())
			for range 3 { // a window reports its size on every frame
				w.layout(s.width, s.height, s.scale, curW, curH, &r)
				time.Sleep(2 * resizeDebounce)
				synctest.Wait()
			}
			var want []string
			if s.want != (image.Point{}) {
				curW, curH = s.want.X, s.want.Y
				want = []string{fmt.Sprintf("resize %dx%d", curW, curH)}
			}
			if got := r.recorded()[before:]; !slices.Equal(got, want) {
				t.Errorf("%vx%v at scale %v requested %q, want %q", s.width, s.height, s.scale, got, want)
			}
		}
	})
}

// TestSignedFields checks the protocol's signed and clamped fields
// against their bytes.
func TestSignedFields(t *testing.T) {
	for _, tt := range []struct {
		name string
		got  []byte
		want []byte
	}{
		{"mouse left of and above", EncodeMouse(-20, -10, 0x0800), le16(0xFFEC, 0xFFF6, 0x0800)},
		{"mouse past int16", EncodeMouse(40000, -40000, 0x1000), le16(0x7FFF, 0x8000, 0x1000)},
		{"wheel", EncodeWheel(-2, 5, -3, true), append(le16(0xFFFE, 5, 0xFFFD), 1)},
		{"resize clamped", EncodeResize(70000, -1), le16(0xFFFF, 0)},
		{"init offsets", EncodeInit(300, -1920, 1080, 1920, 70000, 1, true, false),
			[]byte{0xFF, 0x80, 0xF8, 0xFF, 0xFF, 0x38, 0x04, 0, 0, 0x80, 0x07, 0xFF, 0xFF, 1, 1, 0}},
	} {
		if !bytes.Equal(tt.got, tt.want) {
			t.Errorf("%s: %x, want %x", tt.name, tt.got, tt.want)
		}
	}
	if x, y, b := DecodeMouse(le16(0xFFEC, 0x7FFF, 0x0800)); x != -20 || y != 32767 || b != 0x0800 {
		t.Errorf("DecodeMouse = %d, %d, %#x", x, y, b)
	}
	_, offX, offY, _, _, _, _, _ := DecodeInit([]byte{0, 0x80, 0xF8, 0xFF, 0xFF, 0x38, 0x04, 0, 0, 0, 0, 0, 0, 0})
	if offX != -1920 || offY != 1080 {
		t.Errorf("DecodeInit offsets %d, %d, want -1920, 1080", offX, offY)
	}
}

// TestReadMsgLength checks that ReadMsg refuses a zero length and one
// past maxMsgLen before reserving anything for the payload.
func TestReadMsgLength(t *testing.T) {
	for _, n := range []uint32{0, maxMsgLen + 1, 0xFFFFFFFF} {
		hdr := append(binary.LittleEndian.AppendUint32(nil, n), MsgBitmap)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, _, err := ReadMsg(bytes.NewReader(hdr), nil)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("length %#x accepted", n)
		}
		if grown := after.TotalAlloc - before.TotalAlloc; grown > 1<<20 {
			t.Errorf("length %#x reserved %d bytes", n, grown)
		}
	}
}

// TestChildLogHandlerGroups checks that a child window's log keeps the
// names of attribute groups as key prefixes.
func TestChildLogHandlerGroups(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newChildLogHandler(&buf, slog.LevelInfo)).With("monitor", 1).
		WithGroup("audio").With("rate", 44100).WithGroup("")
	log.Info("started", "channels", 2)
	log.Debug("hidden")
	if got := buf.String(); !strings.HasSuffix(got, "] started, monitor=1, audio.rate=44100, audio.channels=2\n") {
		t.Errorf("log line %q", got)
	}
	// slog.Logger drops an empty group name itself; a handler called
	// directly must return itself for one.
	h := newChildLogHandler(&buf, slog.LevelInfo)
	if got := h.WithGroup(""); got != slog.Handler(h) {
		t.Errorf("WithGroup(\"\") returned %v, not the handler", got)
	}
}

// TestSyncLocks feeds syncLocks a window's focus and lock keys tick by
// tick and checks when it sends the lock keys: at the first focused
// tick, after a reconnect, and when focus returns with them changed
// since the last focused tick, not when they change while focused.
func TestSyncLocks(t *testing.T) {
	const caps, num = rdp.CapsLock, rdp.NumLock
	var s inputState
	var r inputRecorder
	for i, tick := range []struct {
		focused   bool
		locks     rdp.LockKeys
		reconnect bool
		want      string
	}{
		{focused: false, locks: caps},
		{focused: true, locks: num, want: "locks 02"},
		{focused: true, locks: num},
		{focused: true, locks: num | caps}, // Caps Lock pressed in the window
		{focused: false, locks: num | caps},
		{focused: true, locks: num | caps},
		{focused: false, locks: num},
		{focused: false, locks: caps},
		{focused: true, locks: caps, want: "locks 04"},
		{focused: true, locks: caps, reconnect: true, want: "locks 04"},
		{focused: true, locks: caps},
		{focused: false, locks: caps, reconnect: true},
		{focused: true, locks: caps, want: "locks 04"},
	} {
		if tick.reconnect {
			s.locksSent.Store(false)
		}
		r.events = nil
		sent := s.syncLocks(&r, tick.focused, tick.locks)
		if got := strings.Join(r.recorded(), ","); got != tick.want || sent != (tick.want != "") {
			t.Errorf("tick %d: sent %q and reported %t, want %q", i, got, sent, tick.want)
		}
	}
}

// TestShortcutHeld checks which held modifiers make keys shortcuts in
// Unicode mode: Ctrl, Left Alt and the Windows keys, not Shift and not
// Right Alt, which is AltGr on many layouts.
func TestShortcutHeld(t *testing.T) {
	for _, tt := range []struct {
		held []ebiten.Key
		want bool
	}{
		{nil, false},
		{[]ebiten.Key{ebiten.KeyShiftLeft, ebiten.KeyA}, false},
		{[]ebiten.Key{ebiten.KeyAltRight}, false},
		{[]ebiten.Key{ebiten.KeyControlLeft}, true},
		{[]ebiten.Key{ebiten.KeyControlRight}, true},
		{[]ebiten.Key{ebiten.KeyAltLeft}, true},
		{[]ebiten.Key{ebiten.KeyMetaLeft}, true},
		{[]ebiten.Key{ebiten.KeyMetaRight}, true},
		{[]ebiten.Key{ebiten.KeyAltRight, ebiten.KeyControlLeft}, true},
	} {
		pressed := func(k ebiten.Key) bool { return slices.Contains(tt.held, k) }
		if got := shortcutHeld(pressed); got != tt.want {
			t.Errorf("with %v held, shortcutHeld = %t, want %t", tt.held, got, tt.want)
		}
	}
}

// TestAltGr checks when Right Alt reaches the session in Unicode mode:
// not with typed characters, but before a key or button that goes with
// it, until the next typed character, and as a tap when nothing else was
// pressed.
func TestAltGr(t *testing.T) {
	const down, up = "key 38 down extended", "key 38 up extended"
	steps := map[string]func(*altGr, inputSink){
		"press": func(a *altGr, _ inputSink) { a.press() },
		"key":   (*altGr).need, "type": (*altGr).typed, "release": (*altGr).release,
	}
	for _, tt := range []struct{ do, want string }{
		{"press type release", ""},
		{"press release", down + "," + up},
		{"press key key release", down + "," + up},
		{"press key type release", down + "," + up},
		{"press type key release", down + "," + up},
		{"press key type key release", strings.Join([]string{down, up, down, up}, ",")},
		{"key type release", ""},
		{"press type release press release", down + "," + up},
		{"press key release key", down + "," + up},
	} {
		var a altGr
		var r inputRecorder
		for step := range strings.FieldsSeq(tt.do) {
			steps[step](&a, &r)
		}
		if got := strings.Join(r.recorded(), ","); got != tt.want {
			t.Errorf("%s sent %q, want %q", tt.do, got, tt.want)
		}
	}
}
