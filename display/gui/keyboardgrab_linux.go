//go:build gui && !android && (amd64 || arm64)

package gui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/ebitengine/purego"
)

// grabRetry is how long the grab waits before it tries again after the
// viewer's window was not found or the X server refused the grab.
const grabRetry = 250 * time.Millisecond

// maxFocusWindows bounds how many windows, starting at the focused
// one, are checked for the viewer's window.
const maxFocusWindows = 64

// Values from X11's X.h.
const (
	// xKeyPress is the KeyPress event type.
	xKeyPress = 2
	// xKeyRelease is the KeyRelease event type.
	xKeyRelease = 3
	// xKeyEventMask selects KeyPress and KeyRelease events.
	xKeyEventMask = 1<<0 | 1<<1
	// xGrabModeAsync keeps events flowing during a grab.
	xGrabModeAsync = 1
	// xGrabSuccess is the status of a grab that took effect.
	xGrabSuccess = 0
	// xCurrentTime stands for the X server's current time.
	xCurrentTime = 0
	// xPointerRoot is the focus value that follows the pointer. It and
	// None (0) name no window.
	xPointerRoot = 1
	// xAnyPropertyType accepts a property of any type.
	xAnyPropertyType = 0
	// xLongFormat is the format of a property made of C longs.
	xLongFormat = 32
)

// xEvent holds an Xlib XEvent, a union of 24 C longs. On amd64 and
// arm64, XKeyEvent starts with type (an int padded to a long), serial,
// send_event (padded), display and window, so a key event's type is
// the low half of the first long and its window the fifth long.
type xEvent [24]uint

// eventType returns the event's type.
func (e *xEvent) eventType() uint { return e[0] & 0xFFFFFFFF }

// window returns the window a key event was reported for.
func (e *xEvent) window() uint { return e[4] }

// windowList is what XQueryTree's list of children is read through.
// Only as many windows as Xlib reports are read.
type windowList [1 << 12]uint

// longList is what a property made of C longs is read through. Only as
// many items as Xlib reports are read.
type longList [1 << 4]uint

// xlib holds the libX11 functions that the keyboard grab and showWindow
// call.
type xlib struct {
	openDisplay          func(name uintptr) uintptr
	closeDisplay         func(display uintptr) int32
	defaultRoot          func(display uintptr) uint
	grabServer           func(display uintptr) int32
	ungrabServer         func(display uintptr) int32
	deleteProperty       func(display uintptr, w, property uint) int32
	sync                 func(display uintptr, discard bool) int32
	internAtom           func(display uintptr, name string, onlyIfExists bool) uint
	getInputFocus        func(display uintptr, focus *uint, revert *int32) int32
	queryTree            func(display uintptr, w uint, root, parent *uint, children **windowList, n *uint32) int32
	getLongProperty      func(display uintptr, w, property uint, offset, length int, del bool, reqType uint, actualType *uint, actualFormat *int32, n, bytesAfter *uint, data **longList) int32
	freeWindows          func(data *windowList) int32
	freeLongs            func(data *longList) int32
	grabKeyboard         func(display uintptr, w uint, ownerEvents bool, pointerMode, keyboardMode int32, time uint) int32
	ungrabKeyboard       func(display uintptr, time uint) int32
	nextEvent            func(display uintptr, event *xEvent) int32
	sendEvent            func(display uintptr, w uint, propagate bool, mask int, event *xEvent) int32
	flush                func(display uintptr) int32
	detectableAutoRepeat func(display uintptr, detectable bool, supported *int32) bool
}

// loadXlib loads libX11 and binds its functions.
func loadXlib() (*xlib, error) {
	lib, err := purego.Dlopen("libX11.so.6", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("loading libX11: %w", err)
	}
	x := &xlib{}
	for _, f := range []struct {
		name string
		fn   any
	}{
		{"XOpenDisplay", &x.openDisplay},
		{"XCloseDisplay", &x.closeDisplay},
		{"XDefaultRootWindow", &x.defaultRoot},
		{"XGrabServer", &x.grabServer},
		{"XUngrabServer", &x.ungrabServer},
		{"XDeleteProperty", &x.deleteProperty},
		{"XSync", &x.sync},
		{"XInternAtom", &x.internAtom},
		{"XGetInputFocus", &x.getInputFocus},
		{"XQueryTree", &x.queryTree},
		{"XGetWindowProperty", &x.getLongProperty},
		{"XFree", &x.freeWindows},
		{"XFree", &x.freeLongs},
		{"XGrabKeyboard", &x.grabKeyboard},
		{"XUngrabKeyboard", &x.ungrabKeyboard},
		{"XNextEvent", &x.nextEvent},
		{"XSendEvent", &x.sendEvent},
		{"XFlush", &x.flush},
		{"XkbSetDetectableAutoRepeat", &x.detectableAutoRepeat},
	} {
		purego.RegisterLibFunc(f.fn, lib, f.name)
	}
	return x, nil
}

// forwardKeys hands each event the grab receives to forwardKey. It
// runs for the life of the process.
func (x *xlib) forwardKeys(display uintptr) {
	var event xEvent
	for {
		x.nextEvent(display, &event)
		x.forwardKey(display, &event)
	}
}

// forwardKey sends a key event on to the window it was reported for
// and reports whether it did. With owner_events off, that window is
// the grabbed viewer window. Other events are dropped.
func (x *xlib) forwardKey(display uintptr, event *xEvent) bool {
	if t := event.eventType(); t != xKeyPress && t != xKeyRelease {
		return false
	}
	x.sendEvent(display, event.window(), false, xKeyEventMask, event)
	x.flush(display)
	return true
}

// keyboardGrab holds the keyboard for the viewer's window while that
// window has focus and the session is connected, so that the desktop's
// global shortcuts, such as Meta opening KDE Plasma's launcher, reach
// the remote. Under Xwayland, an X11 keyboard grab reaches the
// compositor as an Xwayland keyboard grab, which KWin treats like a
// shortcuts inhibitor.
//
// Ebitengine keeps its own X11 connection private, and a grab belongs
// to the connection that makes it, so the grab uses a second
// connection and hands every key it receives back to the viewer's
// window with XSendEvent. Ebitengine handles those events like any
// other key event.
type keyboardGrab struct {
	x       *xlib
	display uintptr
	window  uint // the viewer's window, once found
	grabbed bool
	broken  bool      // setting up failed, so the grab stays off
	retryAt time.Time // when a failed grab may be tried again
	log     *slog.Logger
}

// newKeyboardGrab returns a keyboard grab when enabled is true, as
// [rdp.Options.GrabKeyboard] asks, and nil otherwise.
func newKeyboardGrab(enabled bool, log *slog.Logger) *keyboardGrab {
	if !enabled {
		return nil
	}
	return &keyboardGrab{log: log}
}

// update holds the keyboard when want is true and releases it when want
// is false. The game loop calls it on every tick; a nil grab does
// nothing.
func (k *keyboardGrab) update(want bool) {
	if k == nil || k.broken || want == k.grabbed {
		return
	}
	if !want {
		k.release()
		return
	}
	if time.Now().Before(k.retryAt) {
		return
	}
	ctx := context.Background()
	if k.display == 0 {
		if err := k.open(); err != nil {
			k.broken = true
			k.log.LogAttrs(ctx, slog.LevelWarn, "keyboard grab unavailable", slog.Any("error", err))
			return
		}
	}
	if err := k.grab(); err != nil {
		k.retryAt = time.Now().Add(grabRetry)
		k.log.LogAttrs(ctx, slog.LevelDebug, "keyboard grab not taken yet", slog.Any("error", err))
	}
}

// open loads libX11, opens the grab's own connection and starts
// handing grabbed keys back to the viewer's window.
//
// The forwarding goroutine waits for events on the connection while the
// game loop grabs and releases, so Xlib must lock it. Ebitengine's GLFW
// port calls XInitThreads when it starts, before the viewer's window
// exists, which makes every later connection thread-safe.
func (k *keyboardGrab) open() error {
	x, err := loadXlib()
	if err != nil {
		return err
	}
	display, err := connect(x)
	if err != nil {
		return err
	}
	k.x, k.display = x, display
	go x.forwardKeys(display)
	return nil
}

// connect opens an X connection for the grab. The connection reports a
// held key as repeated presses, as Ebitengine's own connection does,
// rather than as pairs of release and press, which could reach the
// viewer in different ticks and release the key on the remote.
func connect(x *xlib) (uintptr, error) {
	display := x.openDisplay(0)
	if display == 0 {
		return 0, errors.New("cannot open the X display")
	}
	var supported int32
	x.detectableAutoRepeat(display, true, &supported)
	return display, nil
}

// grab grabs the keyboard for the viewer's window, finding the window
// first if needed.
func (k *keyboardGrab) grab() error {
	if k.window == 0 {
		w, err := k.findWindow()
		if err != nil {
			return err
		}
		k.window = w
	}
	status := k.x.grabKeyboard(k.display, k.window, false, xGrabModeAsync, xGrabModeAsync, xCurrentTime)
	if status != xGrabSuccess {
		return fmt.Errorf("the X server refused the grab with status %d", status)
	}
	k.grabbed = true
	k.log.LogAttrs(context.Background(), slog.LevelInfo, "keyboard grabbed", slog.Any("window", k.window))
	return nil
}

// release gives the keyboard back.
func (k *keyboardGrab) release() {
	k.x.ungrabKeyboard(k.display, xCurrentTime)
	k.x.flush(k.display)
	k.grabbed = false
	k.log.LogAttrs(context.Background(), slog.LevelInfo, "keyboard released")
}

// findWindow returns the viewer's window: the focused window, or one
// below it, whose _NET_WM_PID is this process. The search stays below
// the focused window because the viewer has the focus when it grabs,
// and because reading a window that another client destroys meanwhile
// raises an X error, which ends the process.
func (k *keyboardGrab) findWindow() (uint, error) {
	pid := os.Getpid()
	if pid < 0 {
		return 0, fmt.Errorf("process ID %d is negative", pid)
	}
	pidAtom := k.x.internAtom(k.display, "_NET_WM_PID", true)
	if pidAtom == 0 {
		return 0, errors.New("no window has a _NET_WM_PID")
	}
	var focus uint
	var revert int32
	k.x.getInputFocus(k.display, &focus, &revert)
	if focus <= xPointerRoot {
		return 0, errors.New("no window has the input focus")
	}
	pending := []uint{focus}
	for checked := 0; len(pending) > 0 && checked < maxFocusWindows; checked++ {
		w := pending[0]
		pending = pending[1:]
		if k.windowPID(w, pidAtom) == uint(pid) {
			return w, nil
		}
		pending = append(pending, k.children(w)...)
	}
	return 0, fmt.Errorf("focused window %#x belongs to another process", focus)
}

// windowPID returns the window's _NET_WM_PID, or 0 when it has none.
// libX11 (1.8.14, GetProp.c) hands out no buffer when the read fails or
// the property is missing. The buffer of an empty property, or of one
// made of bytes or shorts, is shorter than a long, so it is not read.
func (k *keyboardGrab) windowPID(w, atom uint) uint {
	var actualType, n, bytesAfter uint
	var format int32
	var data *longList
	k.x.getLongProperty(k.display, w, atom, 0, 1, false, xAnyPropertyType,
		&actualType, &format, &n, &bytesAfter, &data)
	if data == nil {
		return 0
	}
	defer k.x.freeLongs(data)
	if format != xLongFormat || n < 1 {
		return 0
	}
	return data[0]
}

// children returns the window's children. libX11 (1.8.14, QuTree.c)
// hands out no list when the query fails or the window has none.
func (k *keyboardGrab) children(w uint) []uint {
	var root, parent uint
	var list *windowList
	var n uint32
	k.x.queryTree(k.display, w, &root, &parent, &list, &n)
	if list == nil {
		return nil
	}
	defer k.x.freeWindows(list)
	return slices.Clone(list[:min(int(n), len(list))])
}
