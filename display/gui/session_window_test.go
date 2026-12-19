//go:build gui

package gui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"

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
)

// keyEvent is one key event a viewer sent to the server.
type keyEvent struct {
	scancode uint16
	pressed  bool
	extended bool
}

// keyRecorder records the key events a viewer sends.
type keyRecorder struct {
	events []keyEvent
}

// SendKeyboardExtended records the event.
func (r *keyRecorder) SendKeyboardExtended(scancode uint16, pressed, extended bool) error {
	r.events = append(r.events, keyEvent{scancode, pressed, extended})
	return nil
}

// TestForwardKeyboard checks that the broker keeps the release and
// extended-key flags of a child window's key message.
func TestForwardKeyboard(t *testing.T) {
	tests := []struct {
		payload []byte
		want    keyEvent
	}{
		{le16(0x1E, 0), keyEvent{0x1E, true, false}},
		{le16(0x1E, 0x8000), keyEvent{0x1E, false, false}},
		{le16(0x5B, 0x0100), keyEvent{0x5B, true, true}},
		{le16(0x5B, 0x8100), keyEvent{0x5B, false, true}},
	}
	for _, tt := range tests {
		var r keyRecorder
		if err := forwardKeyboard(&r, tt.payload); err != nil {
			t.Fatal(err)
		}
		if len(r.events) != 1 || r.events[0] != tt.want {
			t.Errorf("payload %x sent %+v, want %+v", tt.payload, r.events, tt.want)
		}
	}
}

// stdoutKeys writes each key event to stdout for TestSessionWindow.
type stdoutKeys struct{}

// SendKeyboardExtended writes the event as a msgSessionKey message.
func (stdoutKeys) SendKeyboardExtended(scancode uint16, pressed, extended bool) error {
	var flags uint16
	if extended {
		flags |= 0x0100
	}
	if !pressed {
		flags |= 0x8000
	}
	return WriteMsg(os.Stdout, msgSessionKey, le16(scancode, flags))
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
// connects; key events go to stdout instead of a server. Closing its
// stdin marks the session disconnected, as a failed connection does.
func runSessionChild(grabKeyboard bool, mode rdp.KeyboardMode) int {
	opts := &rdp.Options{Host: "session.test", Width: sessionTestW, Height: sessionTestH,
		NoDPR: true, GrabKeyboard: grabKeyboard, KeyboardMode: mode}
	client, err := rdp.NewClient(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "session viewer:", err)
		return 1
	}
	g := newGame(client, opts, sessionTestW, sessionTestH)
	g.keys = stdoutKeys{}
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		g.disconnected.Store(true)
	}()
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
		fmt.Fprintln(os.Stderr, "viewer exited without closing the session")
		return 1
	}
}

// TestSessionWindow presses keys in a single-window session viewer and
// checks the scancodes and flags it sends, including the extended flag
// of the Windows key, an arrow and the right Ctrl key. F12 must reach
// the server and leave the viewer running for the next key.
// It runs only through scripts/gui-window-test.sh, which
// provides a private Xvfb display.
func TestSessionWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowSessionEnv+"=1")
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		c.t.Fatal(err)
	}
	c.focus()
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
	} {
		c.tapKey(k.key)
		c.expect(msgSessionKey, le16(k.scancode, k.flags))
		c.expect(msgSessionKey, le16(k.scancode, k.flags|0x8000))
	}
	c.checkRemoteShortcuts(msgSessionKey)
	c.disconnect(false)
}
