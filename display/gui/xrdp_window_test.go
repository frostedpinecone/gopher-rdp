//go:build gui

package gui

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"image/png"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

// The TestXrdp...Window tests run the single-window viewer, connected to
// an xrdp container, on the private Xvfb display that
// scripts/gui-window-test.sh provides, and check what the session's X
// server made of the input xdotool gives the viewer. They need
// GOPHER_RDP_XRDP=1 and the image that `just test-xrdp` builds.

// xrdp viewer test settings.
const (
	// windowXrdpEnv makes the test binary run the viewer against xrdp,
	// in "scancode" or "unicode" keyboard mode.
	windowXrdpEnv = "GOPHER_RDP_WINDOW_TEST_XRDP"
	// windowXrdpServerEnv names the container's host:port.
	windowXrdpServerEnv = "GOPHER_RDP_WINDOW_TEST_XRDP_SERVER"
	// windowXrdpPasswordEnv carries the test user's password.
	windowXrdpPasswordEnv = "GOPHER_RDP_WINDOW_TEST_XRDP_PASSWORD"
	// xrdpWindowW is the session's width in pixels. The session's event
	// window covers its top left 400x300 pixels.
	xrdpWindowW = 640
	// xrdpWindowH is the session's height in pixels.
	xrdpWindowH = 480
)

// runXrdpChild connects to the xrdp container and runs the viewer as the
// CLI does: it sets the viewer's callbacks after the connection, and
// logs to stderr. It returns the exit status.
func runXrdpChild(mode rdp.KeyboardMode) int {
	host, port, err := net.SplitHostPort(os.Getenv(windowXrdpServerEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "xrdp viewer:", err)
		return 1
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "xrdp viewer:", err)
		return 1
	}
	opts := &rdp.Options{Host: host, Port: portNum, Username: xrdptest.User,
		Password: os.Getenv(windowXrdpPasswordEnv), Width: xrdpWindowW, Height: xrdpWindowH, Depth: 32,
		Clipboard: true, NoDPR: true, KeyboardMode: mode,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	client, err := rdp.NewClient(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "xrdp viewer:", err)
		return 1
	}
	defer client.Close()
	if err := client.Connect(); err != nil {
		fmt.Fprintln(os.Stderr, "xrdp viewer:", err)
		return 1
	}
	g := newGame(client, opts, xrdpWindowW, xrdpWindowH)
	if err := runWindow(&readyGame{game: g}, xrdpWindowW, xrdpWindowH, true, "gopher-rdp"); err != nil {
		fmt.Fprintln(os.Stderr, "xrdp viewer:", err)
		return 1
	}
	return 0
}

// startXrdpViewer starts the viewer against s in a keyboard mode,
// "scancode" or "unicode", waits for its first tick and for the
// session, and gives it the focus.
func startXrdpViewer(t *testing.T, s *xrdptest.Server, mode string) *windowChild {
	t.Helper()
	c := startTestProcess(t, windowXrdpEnv+"="+mode,
		windowXrdpServerEnv+"="+net.JoinHostPort(s.Host, strconv.Itoa(s.Port)),
		windowXrdpPasswordEnv+"="+s.Password)
	c.window = c.findWindow(`^gopher-rdp$`)
	if _, err := c.poll(msgSessionReady); err != nil {
		t.Fatal(err)
	}
	s.WaitSession()
	c.focus()
	return c
}

// stop ends the viewer, as a lost connection does for the server.
func (c *windowChild) stop() {
	c.t.Helper()
	if err := c.cmd.Process.Kill(); err != nil {
		c.t.Fatal(err)
	}
	_ = c.wait() // the exit status of a killed process
}

// xdotoolRun runs xdotool with args on the test's X display, with no
// viewer, and fails the test if it fails.
func xdotoolRun(t *testing.T, args ...string) {
	t.Helper()
	if _, err := (&windowChild{t: t}).xdotool(args...); err != nil {
		t.Fatal(err)
	}
}

// hold runs xdotool steps such as "keydown 37" one at a time, each
// followed by inputHold, so that the viewer sees each in its own tick.
// A step "tap K" presses and releases key K in two such steps, and
// "press B" button B: xdotool's own key and click commands release
// within one tick, which loses the press.
func (c *windowChild) hold(steps ...string) {
	c.t.Helper()
	for _, step := range steps {
		args := strings.Fields(step)
		switch args[0] {
		case "tap":
			c.hold("keydown "+args[1], "keyup "+args[1])
			continue
		case "press":
			c.hold("mousedown "+args[1], "mouseup "+args[1])
			continue
		}
		c.run(args...)
		time.Sleep(inputHold)
	}
}

// expectXrdpLocks waits until X's indicators in the session show Caps
// Lock and Num Lock as on or off.
func expectXrdpLocks(t *testing.T, s *xrdptest.Server, caps, num string) {
	t.Helper()
	xrdptest.Eventually(t, func() string {
		out := s.MustExec("xset q")
		if !strings.Contains(out, "Caps Lock:   "+caps) || !strings.Contains(out, "Num Lock:    "+num) {
			return fmt.Sprintf("want Caps Lock %s and Num Lock %s; xset reports:\n%s", caps, num, out)
		}
		return ""
	})
}

// TestXrdpSessionWindow checks the viewer in scancode mode against xrdp:
// the ISO key and AltGr type <, > and | with the Slovenian layout, a
// drag holds the button until its end, a flick of the wheel, the
// sideways wheel and the back and forward buttons arrive as X's buttons
// 4, 6 and 7, and 8 and 9, and Caps Lock and Num Lock pressed in the
// viewer turn the session's on, so that the numpad types digits. xrdp
// loses the lock keys a viewer gives the session as it connects
// (roadmap #76), so those are not checked.
func TestXrdpSessionWindow(t *testing.T) {
	requireWindowTest(t)
	s := xrdptest.Start(t)
	restoreLocalLocks(t)
	c := startXrdpViewer(t, s, "scancode")
	// Keycode 94 is the ISO key left of Z, 50 Left Shift, 108 Right Alt
	// and 25 W.
	s.ClearPresses()
	s.MustExec("setxkbmap si")
	c.hold("tap 94", "keydown 50", "tap 94", "keyup 50", "keydown 108", "tap 25", "keyup 108")
	s.ExpectPresses("key less", "key Shift_L", "key greater", "key ISO_Level3_Shift", "key bar")

	checkXrdpDrag(c, s)
	// The pointer stays over the session's event window. xorgxrdp holds
	// back the first vertical click after a direction change, so this
	// session scrolls up only; TestXrdpUnicodeWindow's scrolls down.
	s.ClearPresses()
	c.hold("click --repeat 3 --delay 1 4", "click 6", "click 7", "press 8", "press 9")
	s.ExpectPresses("button 4", "button 4", "button 4", "button 6", "button 7", "button 8", "button 9")

	// Keycode 87 is the numpad's 1.
	s.ClearPresses()
	c.hold("tap 87", "tap Num_Lock", "tap Caps_Lock")
	expectXrdpLocks(t, s, "on", "on")
	c.hold("tap 87", "tap a", "tap Caps_Lock", "tap Num_Lock")
	s.ExpectPresses("key KP_End", "key Num_Lock", "key Caps_Lock", "key KP_1", "key A", "key Caps_Lock", "key Num_Lock")
	expectXrdpLocks(t, s, "off", "off")
}

// cleanupCommand runs a command while a test's cleanups run, after its
// context has ended, and reports a failure.
func cleanupCommand(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), msgTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		t.Errorf("%s %s: %v", name, strings.Join(args, " "), err)
	}
	return out
}

// restoreLocalLocks turns Caps Lock and Num Lock off on the test's X
// display when the test ends, so that a failed check leaves the next
// test none on.
func restoreLocalLocks(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		out := cleanupCommand(t, "xset", "q")
		for name, key := range map[string]string{"Caps Lock:   on": "Caps_Lock", "Num Lock:    on": "Num_Lock"} {
			if bytes.Contains(out, []byte(name)) {
				cleanupCommand(t, "xdotool", "keydown", key)
				cleanupCommand(t, "xdotool", "keyup", key)
			}
		}
	})
}

// checkXrdpDrag drags with the left button over the session's event
// window: X reports one press where it starts and one release where it
// ends, with no release between.
func checkXrdpDrag(c *windowChild, s *xrdptest.Server) {
	c.t.Helper()
	s.ClearPresses()
	c.hold("mousemove --window "+c.window+" 60 60", "mousedown 1",
		"mousemove --window "+c.window+" 120 90", "mousemove --window "+c.window+" 180 120", "mouseup 1")
	want := []xrdptest.Event{{Button: 1, X: 60, Y: 60}, {Button: 1, Released: true, X: 180, Y: 120}}
	xrdptest.Eventually(c.t, func() string {
		if got := s.Events(); !slices.Equal(got, want) {
			return fmt.Sprintf("the drag arrived as %s, want %s", eventPlaces(got), eventPlaces(want))
		}
		return ""
	})
}

// eventPlaces formats events with where they happened.
func eventPlaces(events []xrdptest.Event) string {
	places := make([]string, 0, len(events))
	for _, e := range events {
		places = append(places, fmt.Sprintf("%s at (%d,%d)", e, e.X, e.Y))
	}
	return strings.Join(places, ", ")
}

// TestXrdpUnicodeWindow checks the viewer in Unicode mode against xrdp:
// AltGr+V on the local Slovenian layout types @, Ctrl+C goes as keys,
// the key that types Z on the Slovenian layout and Y on the US one types
// z in the session's US layout, and a flick of the wheel scrolls down.
// xrdp 0.10.1 types a character only if the US layout the client
// announces has it, so it drops č, é and emoji.
func TestXrdpUnicodeWindow(t *testing.T) {
	requireWindowTest(t)
	s := xrdptest.Start(t)
	xdotoolRun(t, "exec", "--sync", "setxkbmap", "si")
	t.Cleanup(func() { cleanupCommand(t, "setxkbmap", "us") })
	c := startXrdpViewer(t, s, "unicode")
	// A freshly focused window under Xvfb can lose the first character
	// typed (roadmap #17), so a throwaway one goes first.
	c.hold("type x")
	time.Sleep(10 * inputHold)
	s.ClearPresses()
	// Keycode 108 is AltGr on the Slovenian layout, which goes as Right
	// Alt; xrdp types @ with Shift and 2 on the session's US layout.
	// Keycode 37 is Left Ctrl and 54 C.
	c.hold("keydown 108", "tap 55", "keyup 108", "keydown 37", "tap 54", "keyup 37")
	s.ExpectPresses("key Alt_R", "key Shift_L", "key at", "key Control_L", "key c")

	s.ClearPresses()
	c.hold("tap 29")
	s.ExpectPresses("key z")

	s.ClearPresses()
	c.hold("mousemove --window "+c.window+" 100 100", "click --repeat 2 --delay 1 5")
	s.ExpectPresses("button 5", "button 5")
}

// localClipboard owns the test X display's clipboard with an xclip
// process that the test can end.
type localClipboard struct {
	t   *testing.T
	cmd *exec.Cmd
}

// requireXclip fails the test unless xclip, which the viewer uses for
// the X clipboard, is installed.
func requireXclip(t *testing.T) *localClipboard {
	t.Helper()
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Fatalf("the clipboard checks need xclip: %v", err)
	}
	l := &localClipboard{t: t}
	t.Cleanup(l.clear)
	return l
}

// set puts text on the local clipboard and waits until xclip reads it.
func (l *localClipboard) set(text string) {
	l.t.Helper()
	l.clear()
	cmd := exec.CommandContext(l.t.Context(), "xclip", "-selection", "clipboard", "-quiet")
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Start(); err != nil {
		l.t.Fatal(err)
	}
	l.cmd = cmd
	xrdptest.Eventually(l.t, func() string {
		if got, err := localText(l.t); err != nil || got != text {
			return fmt.Sprintf("the local clipboard holds %q (%v), want %q", got, err, text)
		}
		return ""
	})
}

// clear ends the test's xclip, which leaves the clipboard without an
// owner if it still owned it.
func (l *localClipboard) clear() {
	if l.cmd == nil {
		return
	}
	_ = l.cmd.Process.Kill()
	_ = l.cmd.Wait() // the exit status of a killed process
	l.cmd = nil
}

// localText returns the text xclip reads from the local clipboard.
func localText(t *testing.T) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), msgTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o").Output()
	return string(out), err
}

// localImageReport reads the local clipboard's PNG and returns "" if it
// is a 4x3 image of want, or what it found instead.
func localImageReport(t *testing.T, want color.RGBA) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), msgTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-t", "image/png", "-o").Output()
	if err != nil {
		return fmt.Sprintf("no PNG on the local clipboard: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		return fmt.Sprintf("the local clipboard's PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 4 || b.Dy() != 3 {
		return fmt.Sprintf("the local image is %v, want 4x3", b)
	}
	for y := range 3 {
		for x := range 4 {
			if got := color.RGBAModel.Convert(img.At(x, y)); got != want {
				return fmt.Sprintf("local pixel (%d, %d) is %v, want %v", x, y, got, want)
			}
		}
	}
	return ""
}

// TestXrdpClipboardWindow checks the viewer's clipboard against xrdp:
// each of 20 pastes with Ctrl+V puts the new local text on the session's
// clipboard, read once V has arrived; that read asks the client, which
// answers with its newest text, so it cannot show whether V came after
// the session took the offer; text copied in the session
// reaches the local clipboard, and so does an image copied there with
// pixels whose fourth bytes are 0, as an opaque PNG; and a new viewer
// connecting with nothing copied locally leaves the session's copy
// there. xrdp 0.10.1 does not
// offer its clipboard to a new connection, so the new viewer cannot
// give the local clipboard that copy.
func TestXrdpClipboardWindow(t *testing.T) {
	requireWindowTest(t)
	s := xrdptest.Start(t)
	local := requireXclip(t)
	c := startXrdpViewer(t, s, "scancode")
	for i := range 20 {
		text := fmt.Sprintf("paste %d, žabe", i)
		local.set(text)
		s.ClearPresses()
		// Keycode 37 is Left Ctrl and 55 V.
		c.hold("keydown 37", "tap 55", "keyup 37")
		s.ExpectPresses("key Control_L", "key v")
		if got, err := s.Clipboard(); err != nil || got != text {
			t.Fatalf("paste %d: after V the session's clipboard held %q (%v), want %q", i, got, err, text)
		}
	}

	expectLocal := func(want string) {
		t.Helper()
		xrdptest.Eventually(t, func() string {
			if got, err := localText(t); err != nil || got != want {
				return fmt.Sprintf("the local clipboard holds %q (%v), want %q", got, err, want)
			}
			return ""
		})
	}
	s.Copy("from xrdp, čebela")
	expectLocal("from xrdp, čebela")
	image := color.RGBA{0x20, 0x80, 0xE0, 0xFF}
	s.CopyImage(xrdptest.BMP(4, 3, image))
	xrdptest.Eventually(t, func() string { return localImageReport(t, image) })

	// The viewer's xclip keeps the text after the viewer ends; the
	// test's own copy replaces it, and ending that leaves the local
	// clipboard empty.
	s.Copy("before the reconnect")
	expectLocal("before the reconnect")
	c.stop()
	local.set("stale")
	local.clear()
	if text, err := localText(t); err == nil {
		t.Fatalf("the local clipboard still holds %q", text)
	}
	startXrdpViewer(t, s, "scancode")
	time.Sleep(time.Second) // for an offer the new viewer might make
	if got, err := s.Clipboard(); err != nil || got != "before the reconnect" {
		t.Errorf("after the reconnect the session's clipboard holds %q (%v)", got, err)
	}
}
