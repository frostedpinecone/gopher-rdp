//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// sentEvent is one XSendEvent call the fake X server saw.
type sentEvent struct {
	window    uint
	propagate bool
	mask      int
	event     xEvent
}

// fakeProp is a _NET_WM_PID property as the fake X server reports it.
type fakeProp struct {
	value  uint
	format int32
	n      uint
}

// fakeX stands in for libX11 in the keyboard grab's unit tests.
type fakeX struct {
	focus      uint
	pids       map[uint]uint     // _NET_WM_PID of each window that has one
	props      map[uint]fakeProp // _NET_WM_PID properties of other shapes
	children   map[uint][]uint   // children of each window that has some
	counts     map[uint]uint32   // child counts reported instead of the real ones
	grabStatus int32
	grabs      []uint // windows XGrabKeyboard was called for
	ungrabs    int
	flushes    int
	sent       []sentEvent
	allocs     int // buffers handed out, each to be freed once
	frees      int
	display    uintptr // what XOpenDisplay returns
	autoRepeat []uintptr
	detectable []bool
}

// xlib returns libX11 functions backed by f.
func (f *fakeX) xlib() *xlib {
	return &xlib{
		openDisplay: func(uintptr) uintptr { return f.display },
		internAtom:  func(uintptr, string, bool) uint { return 0x1F0 },
		getInputFocus: func(_ uintptr, focus *uint, _ *int32) int32 {
			*focus = f.focus
			return 1
		},
		queryTree: func(_ uintptr, w uint, _, _ *uint, children **windowList, n *uint32) int32 {
			kids, ok := f.children[w]
			if !ok {
				return 1
			}
			var list windowList
			copy(list[:], kids)
			*children, *n = &list, uint32(len(kids))
			if count, ok := f.counts[w]; ok {
				*n = count
			}
			f.allocs++
			return 1
		},
		getLongProperty: func(_ uintptr, w, _ uint, _, _ int, _ bool, _ uint, _ *uint, format *int32, n, _ *uint, data **longList) int32 {
			prop, ok := f.props[w]
			if pid, has := f.pids[w]; has {
				prop, ok = fakeProp{pid, 32, 1}, true
			}
			if !ok {
				return 0
			}
			*data, *format, *n = &longList{prop.value}, prop.format, prop.n
			f.allocs++
			return 0
		},
		freeWindows: func(*windowList) int32 { f.frees++; return 1 },
		freeLongs:   func(*longList) int32 { f.frees++; return 1 },
		grabKeyboard: func(_ uintptr, w uint, _ bool, _, _ int32, _ uint) int32 {
			f.grabs = append(f.grabs, w)
			return f.grabStatus
		},
		ungrabKeyboard: func(uintptr, uint) int32 { f.ungrabs++; return 1 },
		flush:          func(uintptr) int32 { f.flushes++; return 1 },
		sendEvent: func(_ uintptr, w uint, propagate bool, mask int, e *xEvent) int32 {
			f.sent = append(f.sent, sentEvent{w, propagate, mask, *e})
			return 1
		},
		detectableAutoRepeat: func(display uintptr, detectable bool, _ *int32) bool {
			f.autoRepeat = append(f.autoRepeat, display)
			f.detectable = append(f.detectable, detectable)
			return true
		},
	}
}

// fakeGrab returns a keyboard grab whose connection is f.
func fakeGrab(f *fakeX) *keyboardGrab {
	return &keyboardGrab{x: f.xlib(), display: 0x51, log: slog.New(slog.DiscardHandler)}
}

// ownPID returns this process's ID as _NET_WM_PID holds it.
func ownPID() uint { return uint(os.Getpid()) }

// TestForwardKey checks that only key presses and releases go on, each
// to the window it was reported for, unchanged, with both key event
// masks and without propagation. The upper half of an event's first
// long is padding on amd64 and arm64 and must not change its type.
func TestForwardKey(t *testing.T) {
	tests := []struct {
		typ  uint
		want bool
	}{
		{2, true},   // KeyPress
		{3, true},   // KeyRelease
		{4, false},  // ButtonPress
		{9, false},  // FocusIn
		{34, false}, // MappingNotify
	}
	for _, tt := range tests {
		f := &fakeX{}
		var e xEvent
		e[0] = 0xDEADBEEF<<32 | tt.typ
		e[4] = 0x0340_0007
		e[13] = 0x85 // a keycode, carried along unchanged
		if got := f.xlib().forwardKey(0x51, &e); got != tt.want {
			t.Errorf("type %d: forwarded %v, want %v", tt.typ, got, tt.want)
		}
		if !tt.want {
			if len(f.sent) != 0 {
				t.Errorf("type %d: sent %+v", tt.typ, f.sent)
			}
			continue
		}
		want := sentEvent{window: 0x0340_0007, propagate: false, mask: 3, event: e}
		if len(f.sent) != 1 || f.sent[0] != want || f.flushes != 1 {
			t.Errorf("type %d: sent %+v with %d flushes, want %+v and one flush",
				tt.typ, f.sent, f.flushes, want)
		}
	}
}

// TestNewKeyboardGrab checks that the option turns the grab on, and
// that a nil grab ignores updates.
func TestNewKeyboardGrab(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		if got := newKeyboardGrab(enabled, slog.New(slog.DiscardHandler)) != nil; got != enabled {
			t.Errorf("enabled %v: grab on %v", enabled, got)
		}
	}
	var none *keyboardGrab
	none.update(true)
	none.update(false)
}

// TestGrabWindowSearch checks which window the grab takes: the focused
// window when it is this process's, else the first of this process's
// windows below it, and none when the focus is elsewhere or on no
// window, or when _NET_WM_PID is empty or not made of longs. Every
// buffer Xlib hands out is freed.
func TestGrabWindowSearch(t *testing.T) {
	pid := ownPID()
	tests := []struct {
		name     string
		focus    uint
		pids     map[uint]uint
		props    map[uint]fakeProp
		children map[uint][]uint
		want     uint // 0 for an error
	}{
		{"focused window is ours", 0x0400_0001,
			map[uint]uint{0x0400_0001: pid}, nil, nil, 0x0400_0001},
		{"ours below a frame", 0x0200_0001,
			map[uint]uint{0x0200_0003: pid + 1, 0x0400_0001: pid, 0x0400_0002: pid}, nil,
			map[uint][]uint{0x0200_0001: {0x0200_0002, 0x0200_0003}, 0x0200_0002: {0x0400_0001}, 0x0200_0003: {0x0400_0002}},
			0x0400_0001},
		{"another process's window", 0x0600_0001,
			map[uint]uint{0x0600_0001: pid + 1, 0x0600_0002: pid + 2}, nil,
			map[uint][]uint{0x0600_0001: {0x0600_0002}}, 0},
		{"focus is None", 0, map[uint]uint{0: pid}, nil, nil, 0},
		{"focus is PointerRoot", 1, map[uint]uint{1: pid}, nil, nil, 0},
		{"_NET_WM_PID of bytes", 0x0400_0001, nil,
			map[uint]fakeProp{0x0400_0001: {pid, 8, 1}}, nil, 0},
		{"empty _NET_WM_PID", 0x0400_0001, nil,
			map[uint]fakeProp{0x0400_0001: {pid, 32, 0}}, nil, 0},
	}
	for _, tt := range tests {
		f := &fakeX{focus: tt.focus, pids: tt.pids, props: tt.props, children: tt.children}
		got, err := fakeGrab(f).findWindow()
		switch {
		case tt.want == 0 && err == nil:
			t.Errorf("%s: found %#x, want an error", tt.name, got)
		case tt.want != 0 && (err != nil || got != tt.want):
			t.Errorf("%s: found %#x, %v; want %#x", tt.name, got, err, tt.want)
		}
		if f.frees != f.allocs {
			t.Errorf("%s: freed %d of %d buffers", tt.name, f.frees, f.allocs)
		}
	}
}

// TestGrabWindowSearchLimit checks that the search gives up after
// maxFocusWindows windows instead of walking a whole tree, and reads no
// more children than its list holds when Xlib reports more.
func TestGrabWindowSearchLimit(t *testing.T) {
	f := &fakeX{focus: 0x0100_0000, pids: map[uint]uint{}, children: map[uint][]uint{}}
	for i := range uint(maxFocusWindows) {
		f.children[0x0100_0000+i] = []uint{0x0100_0000 + i + 1}
	}
	f.pids[0x0100_0000+maxFocusWindows] = ownPID()
	if got, err := fakeGrab(f).findWindow(); err == nil {
		t.Errorf("found %#x past the limit", got)
	}
	f.pids[0x0100_0000+maxFocusWindows-1] = ownPID()
	if got, err := fakeGrab(f).findWindow(); err != nil || got != 0x0100_0000+maxFocusWindows-1 {
		t.Errorf("last window within the limit: found %#x, %v", got, err)
	}

	f = &fakeX{focus: 0x0200_0001, pids: map[uint]uint{0x0200_0003: ownPID()},
		children: map[uint][]uint{0x0200_0001: {0x0200_0002, 0x0200_0003}},
		counts:   map[uint]uint32{0x0200_0001: 5000}}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("with 5000 children reported: reading the list panicked: %v", r)
		}
	}()
	if got, err := fakeGrab(f).findWindow(); err != nil || got != 0x0200_0003 {
		t.Errorf("with 5000 children reported: found %#x, %v", got, err)
	}
}

// TestKeyboardGrabUpdate drives the grab through a refusal, the retry
// delay, a grab of the window found first, and a release.
func TestKeyboardGrabUpdate(t *testing.T) {
	f := &fakeX{focus: 0x0400_0001, pids: map[uint]uint{0x0400_0001: ownPID()}, grabStatus: 1}
	k := fakeGrab(f)
	k.update(true)
	k.update(true)
	if len(f.grabs) != 1 || k.grabbed {
		t.Fatalf("after a refusal: %d grab attempts, grabbed %v; want 1, false", len(f.grabs), k.grabbed)
	}
	// The window stays the one found first, even when the focus moves.
	f.focus, f.grabStatus = 0x0600_0001, 0
	k.retryAt = time.Now().Add(-time.Millisecond)
	k.update(true)
	if len(f.grabs) != 2 || f.grabs[1] != 0x0400_0001 || !k.grabbed {
		t.Fatalf("after the retry delay: grabs %#x, grabbed %v", f.grabs, k.grabbed)
	}
	k.update(true)
	k.update(false)
	k.update(false)
	if len(f.grabs) != 2 || f.ungrabs != 1 || k.grabbed {
		t.Fatalf("after release: %d grabs, %d ungrabs, grabbed %v; want 2, 1, false",
			len(f.grabs), f.ungrabs, k.grabbed)
	}
	if f.flushes == 0 {
		t.Error("the release was not flushed")
	}
}

// TestKeyboardGrabUnavailable checks that a grab without an X display
// warns once and then stays off.
func TestKeyboardGrabUnavailable(t *testing.T) {
	t.Setenv("DISPLAY", "")
	var log bytes.Buffer
	k := &keyboardGrab{log: slog.New(slog.NewTextHandler(&log, nil))}
	k.update(true)
	k.update(true)
	if n := strings.Count(log.String(), "keyboard grab unavailable"); n != 1 || !k.broken {
		t.Errorf("warned %d times, broken %v; want once, true:\n%s", n, k.broken, log.String())
	}
}

// TestConnect checks that the grab's connection reports held keys as
// repeated presses, and that a display that cannot open is an error.
func TestConnect(t *testing.T) {
	f := &fakeX{display: 0x51}
	display, err := connect(f.xlib())
	if err != nil || display != 0x51 {
		t.Fatalf("connect: %#x, %v", display, err)
	}
	if len(f.autoRepeat) != 1 || f.autoRepeat[0] != 0x51 || !f.detectable[0] {
		t.Errorf("detectable auto-repeat set on %#x to %v, want once on 0x51 to true",
			f.autoRepeat, f.detectable)
	}
	f = &fakeX{}
	if _, err := connect(f.xlib()); err == nil || len(f.autoRepeat) != 0 {
		t.Errorf("no display: error %v, auto-repeat calls %d", err, len(f.autoRepeat))
	}
}
