//go:build gui

package gui

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"os"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// Session window test settings.
const (
	// windowSessionEnv makes the test binary run a single-window session
	// viewer whose key events go to stdout: "1" without the keyboard
	// grab, "grab" with it, "unicode" without the grab in Unicode mode.
	windowSessionEnv = "GOPHER_RDP_WINDOW_TEST_SESSION"
	// sessionTestW is the session window's width in pixels.
	sessionTestW = 640
	// sessionTestH is the session window's height in pixels.
	sessionTestH = 400
	// msgSessionReady tells the test that the session's game loop runs.
	msgSessionReady byte = 0x50
	// msgSessionKey carries one key event the session sent, as
	// [scancode:u16][flags:u16] with the release and extended flags.
	msgSessionKey byte = 0x51
	// msgSessionMouse carries one pointer event, as MsgMouse does.
	msgSessionMouse byte = 0x52
	// msgSessionResize carries one resize request, as MsgChildResize does.
	msgSessionResize byte = 0x53
	// msgSessionLocks carries the lock keys the session was given, as
	// [toggle flags:u8].
	msgSessionLocks byte = 0x54
	// msgSessionReconnect, sent to the viewer, runs its client's
	// reconnected callback.
	msgSessionReconnect byte = 0x55
	// msgSessionMouseX carries one back or forward button event, as
	// MsgMouseX does.
	msgSessionMouseX byte = 0x56
	// msgSessionPointer, sent to the viewer with a pointer shape encoded
	// as [EncodeCursorShape] does, gives it to the viewer as a session's
	// pointer update does.
	msgSessionPointer byte = 0x57
	// msgSessionPointerAgain, sent to the viewer, gives it the last
	// pointer update again, as the client repeats a cached pointer.
	msgSessionPointerAgain byte = 0x58
	// msgSessionPointerImage answers each pointer message with [1] when
	// the window's pointer image stayed the same, else [0].
	msgSessionPointerImage byte = 0x59
	// msgSessionEnd, sent to the viewer, runs its client's disconnect
	// callback with errTestLogoff, as a server logoff does.
	msgSessionEnd byte = 0x5A
	// msgSessionFill, sent to the viewer, fills its screen with white,
	// or with the red, green and blue bytes it carries, as a session's
	// drawing does.
	msgSessionFill byte = 0x5B
	// msgSessionStall, sent to the viewer with [1] or [0], runs its
	// client's stall callback: the connection stopped answering, or
	// answers again.
	msgSessionStall byte = 0x5C
	// msgSessionDialog tells the test, from the viewer of a real server,
	// that the session's dialog opened, [1], or closed, [0], at the tick
	// that first saw the change.
	msgSessionDialog byte = 0x5D
)

// TestForwardKeyboard checks that the broker keeps the release and
// extended-key flags of a child window's key message.
func TestForwardKeyboard(t *testing.T) {
	tests := []struct {
		payload []byte
		want    string
	}{
		{le16(0x1E, 0), "key 1e down"},
		{le16(0x1E, 0x8000), "key 1e up"},
		{le16(0x5B, 0x0100), "key 5b down extended"},
		{le16(0x5B, 0x8100), "key 5b up extended"},
	}
	for _, tt := range tests {
		var r inputRecorder
		if !forwardInput(&r, MsgKeyboard, tt.payload, 0, 0) {
			t.Fatalf("payload %x not taken as input", tt.payload)
		}
		if len(r.events) != 1 || r.events[0] != tt.want {
			t.Errorf("payload %x sent %q, want %q", tt.payload, r.events, tt.want)
		}
	}
}

// stdoutSink writes the session's input to stdout for the session
// window tests: keys as msgSessionKey, the pointer as msgSessionMouse
// and resize requests as msgSessionResize. The resize timer writes from
// its own goroutine.
type stdoutSink struct {
	mu sync.Mutex
}

// write writes one message.
func (s *stdoutSink) write(kind byte, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := WriteMsg(os.Stdout, kind, payload); err != nil {
		fmt.Fprintln(os.Stderr, "session viewer:", err)
	}
}

// key writes a msgSessionKey.
func (s *stdoutSink) key(scancode uint16, pressed, extended bool) {
	var flags uint16
	if extended {
		flags |= 0x0100
	}
	if !pressed {
		flags |= 0x8000
	}
	s.write(msgSessionKey, le16(scancode, flags))
}

// lockKeys writes a msgSessionLocks.
func (s *stdoutSink) lockKeys(k rdp.LockKeys) {
	s.write(msgSessionLocks, []byte{byte(k)})
}

// pause writes Pause as a msgSessionKey, as the protocol sends it: Ctrl
// with EXTENDED1.
func (s *stdoutSink) pause() {
	s.write(msgSessionKey, le16(0x1D, 0x0200))
}

// unicode writes a MsgUnicodeInput.
func (s *stdoutSink) unicode(unit uint16, pressed bool) {
	var flags uint16
	if !pressed {
		flags = 0x8000
	}
	s.write(MsgUnicodeInput, EncodeUnicode(unit, flags))
}

// mouse writes a msgSessionMouse.
func (s *stdoutSink) mouse(x, y int, flags uint16) {
	s.write(msgSessionMouse, EncodeMouse(x, y, flags))
}

// mouseX writes a msgSessionMouseX.
func (s *stdoutSink) mouseX(x, y int, flags uint16) {
	s.write(msgSessionMouseX, EncodeMouse(x, y, flags))
}

// wheel writes a MsgWheel.
func (s *stdoutSink) wheel(x, y, steps int, horizontal bool) {
	s.write(MsgWheel, EncodeWheel(x, y, steps, horizontal))
}

// resize writes a msgSessionResize.
func (s *stdoutSink) resize(width, height int) {
	s.write(msgSessionResize, EncodeResize(width, height))
}

// readyGame reports on stdout when the session's game loop first runs.
type readyGame struct {
	*game
	once sync.Once
}

// Update reports the first tick, then runs the session.
func (r *readyGame) Update() error {
	var err error
	r.once.Do(func() { err = WriteMsg(os.Stdout, msgSessionReady, nil) })
	if err != nil {
		return err
	}
	return r.game.Update()
}

// runSessionChild runs a single-window session viewer for
// TestSessionWindow and returns the exit status. Its client never
// connects; key events go to stdout instead of a server, and messages
// on its stdin act as [serveSessionChild] says. It succeeds when Right
// Ctrl+F4 closed the session, or when the ended dialog's OK closed the
// window after a msgSessionEnd.
func runSessionChild(grabKeyboard bool, mode rdp.KeyboardMode) int {
	opts := &rdp.Options{Host: "session.test", Width: sessionTestW, Height: sessionTestH,
		NoDPR: true, GrabKeyboard: grabKeyboard, KeyboardMode: mode}
	client, err := rdp.NewClient(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session viewer:", err)
		return 1
	}
	g := newGame(client, opts, sessionTestW, sessionTestH)
	sink := &stdoutSink{}
	g.input = sink
	go serveSessionChild(g, sink)
	if err := runWindow(&readyGame{game: g}, sessionTestW, sessionTestH, true, "gopher-rdp"); err != nil {
		fmt.Fprintln(os.Stderr, "session viewer:", err)
		return 1
	}
	select {
	case <-client.SessionDone():
		if !errors.Is(client.DisconnectCause(), display.ErrDisconnectShortcut) {
			fmt.Fprintln(os.Stderr, "viewer lost the disconnect shortcut", client.DisconnectCause())
			return 1
		}
		return 0
	default:
	}
	if kind, cause := g.dialog.state(); kind == dialogEnded && errors.Is(cause, errTestLogoff) {
		return 0
	}
	fmt.Fprintln(os.Stderr, "viewer exited without closing the session")
	return 1
}

// serveSessionChild applies the messages on the session viewer's stdin:
// a msgSessionReconnect runs the reconnected callback, a
// msgSessionPointer gives the viewer a pointer shape, which a
// msgSessionPointerAgain repeats, a msgSessionEnd ends the session as a
// logoff does, a msgSessionFill fills the screen and a msgSessionStall
// runs the stall callback. Closing stdin ends the session, so that the
// window shows the ended dialog.
func serveSessionChild(g *game, sink *stdoutSink) {
	var last *rdp.PointerUpdate
	for {
		kind, payload, err := ReadMsg(os.Stdin, nil)
		if err != nil {
			break
		}
		switch kind {
		case msgSessionReconnect:
			g.client.GetOnReconnected()()
		case msgSessionPointer:
			last = sessionPointer(payload)
			sink.write(msgSessionPointerImage, pointerImageKept(g, last))
		case msgSessionPointerAgain:
			sink.write(msgSessionPointerImage, pointerImageKept(g, last))
		case msgSessionEnd:
			g.client.GetOnDisconnect()(errTestLogoff)
		case msgSessionFill:
			fill := white
			if len(payload) == 3 {
				fill = color.NRGBA{payload[0], payload[1], payload[2], 0xFF}
			}
			g.mu.Lock()
			g.screen.Fill(fill)
			g.mu.Unlock()
		case msgSessionStall:
			g.client.GetOnStall()(len(payload) == 1 && payload[0] == 1)
		}
	}
	g.dialog.ended(nil, time.Now())
}

// sessionPointer reads a pointer shape encoded as [EncodeCursorShape]
// does as the update a session sends.
func sessionPointer(p []byte) *rdp.PointerUpdate {
	le := binary.LittleEndian
	return &rdp.PointerUpdate{
		Type: rdp.PointerShape, CacheIndex: le.Uint16(p[1:]), HotSpotX: le.Uint16(p[3:]), HotSpotY: le.Uint16(p[5:]),
		Width: le.Uint16(p[7:]), Height: le.Uint16(p[9:]), Data: p[11:],
	}
}

// pointerImageKept gives the viewer a pointer update and returns the
// msgSessionPointerImage payload saying whether its pointer image stayed.
func pointerImageKept(g *game, u *rdp.PointerUpdate) []byte {
	g.mu.Lock()
	before := g.cursor.img
	g.mu.Unlock()
	g.setPointer(u)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cursor.img == before {
		return []byte{1}
	}
	return []byte{0}
}

// TestSessionWindow presses keys in a single-window session viewer and
// checks the scancodes and flags it sends, including the extended flag
// of the Windows key, an arrow and the right Ctrl key. F12 must reach
// the server and leave the viewer running for the next key. It then
// checks the pointer and the debounced resize requests, whose timer
// runs on its own goroutine, as -race shows. It runs only through
// scripts/gui-window-test.sh, which provides a private Xvfb display.
func TestSessionWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=1")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	// The first focused tick sends the lock keys' states, all off on
	// Xvfb. TestChildWindow checks the focus changes: this window takes
	// the focus back from the root window within a tick (roadmap #65).
	c.focus()
	c.expect(msgSessionLocks, []byte{0x00})
	// After a reconnect the viewer sends the lock keys' states again and
	// presses a held key again. The key repeats after half a second, so
	// the check releases it sooner: a press between the lock keys and
	// the release is the one sent again.
	c.run("keydown", "a")
	c.expect(msgSessionKey, le16(0x1E, 0))
	c.send(msgSessionReconnect, nil)
	c.expect(msgSessionLocks, []byte{0x00})
	c.run("keyup", "a")
	c.expect(msgSessionKey, le16(0x1E, 0))
	c.expect(msgSessionKey, le16(0x1E, 0x8000))
	for _, k := range []struct {
		key      string
		scancode uint16
		flags    uint16
	}{
		{"Super_L", 0x5B, 0x0100},
		{"Right", 0x4D, 0x0100},
		// Keycode 105 is Right Ctrl: `xdotool keydown Control_R` also
		// presses Left Ctrl (keycode 37) on Xvfb, which a keyboard does not.
		{"105", 0x1D, 0x0100},
		{"F12", 0x58, 0},
		{"a", 0x1E, 0},
		{"94", 0x56, 0}, // the key left of Z on ISO keyboards
	} {
		c.tapKey(k.key)
		c.expect(msgSessionKey, le16(k.scancode, k.flags))
		c.expect(msgSessionKey, le16(k.scancode, k.flags|0x8000))
	}
	// Pause (keycode 127) is sent once, with no release: the next key
	// message is F4's.
	c.tapKey("127")
	c.expect(msgSessionKey, le16(0x1D, 0x0200))
	c.checkBreak(msgSessionKey)
	c.checkChords(msgSessionKey, msgSessionLocks, msgSessionReconnect)
	c.checkTaps(msgSessionKey)
	c.checkRemoteShortcuts(msgSessionKey)
	checkSessionMouse(c)
	c.checkResizeRequests(msgSessionResize)
	checkFullscreen(c, msgSessionResize)
	c.disconnect(false)
}

// checkSessionMouse moves the pointer and clicks the left button in the
// session window, and checks the events it sends.
func checkSessionMouse(c *windowChild) {
	c.t.Helper()
	// An earlier run can leave the pointer where the check moves it, which
	// would report no move.
	c.run("mousemove", "--window", c.window, "60", "40")
	time.Sleep(inputHold)
	c.drain()
	c.run("mousemove", "--window", c.window, "100", "50")
	c.expect(msgSessionMouse, le16(100, 50, 0x0800))
	c.run("mousedown", "1")
	c.expect(msgSessionMouse, le16(100, 50, 0x9000))
	c.run("mouseup", "1")
	c.expect(msgSessionMouse, le16(100, 50, 0x1000))
	checkWheel(c, MsgWheel)
	checkBackForward(c, msgSessionMouseX)
}
