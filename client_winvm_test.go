package rdp

import (
	"bytes"
	"fmt"
	"image/color"
	"image/png"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/wintest"
	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// windowsClient signs the test account in to the Windows machine at
// 1024x768 with NLA and waits for its desktop session. setup sets
// callbacks before the client connects.
func windowsClient(t *testing.T, s *wintest.Server, setup func(*Client)) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: s.Host, Port: s.Port, Username: s.User, Password: s.Password,
		RequireNLA: true, Width: 1024, Height: 768, Depth: 32, Clipboard: true})
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(c)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("connecting to Windows: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s.WaitSession()
	return c
}

// windowsEvents opens the event window with a keyboard layout and clicks
// it at (200, 150), which gives it the keyboard.
func windowsEvents(t *testing.T, s *wintest.Server, c *Client, layout string) {
	t.Helper()
	s.StartEvents(layout)
	s.FocusEvents(func() { click(t, c, 200, 150) })
}

// click moves the pointer to a point on the session's screen and presses
// and releases the left button there.
func click(t *testing.T, c *Client, x, y int) {
	t.Helper()
	for _, flags := range []uint16{0x0800, 0x9000, 0x1000} { // move, press the left button, release it
		if err := c.SendMouse(x, y, flags); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWindowsDraws checks that the event window's blue reaches the
// client's framebuffer where the window is, and not beside it.
func TestWindowsDraws(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	windowsEvents(t, s, c, "en-US")
	pixel := func(x, y int) string {
		pix, w, h := c.FramebufferTopDown()
		if w != 1024 || h != 768 {
			return fmt.Sprintf("a %dx%d framebuffer", w, h)
		}
		at := (y*w + x) * 4
		return fmt.Sprintf("#%02x%02x%02x", pix[at], pix[at+1], pix[at+2])
	}
	wintest.Eventually(t, func() string {
		if got := pixel(200, 150); got != "#0080ff" {
			return "the event window at (200, 150) is " + got + ", want #0080ff"
		}
		return ""
	})
	if got := pixel(700, 500); got == "#0080ff" {
		t.Errorf("the desktop at (700, 500), beside the event window, has the window's color")
	}
}

// TestWindowsKeyboard types scancodes and checks the keys and characters
// Windows made of them: with the US layout, A and the ISO key left of Z
// (scancode 0x56); with the Slovenian one, that key, which types < and >,
// and AltGr+W, which types |; then Pause, and Ctrl+Break, which stops a
// console program.
func TestWindowsKeyboard(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	windowsEvents(t, s, c, "en-US")
	tap(t, c, 0x1E)
	tap(t, c, 0x56)
	s.ExpectEvents("key A", "char 97", "key OemBackslash", "char 92")

	windowsEvents(t, s, c, "sl-SI")
	tap(t, c, 0x56)
	if err := c.SendKeyboard(0x2A, true); err != nil { // Left Shift
		t.Fatal(err)
	}
	tap(t, c, 0x56)
	if err := c.SendKeyboard(0x2A, false); err != nil {
		t.Fatal(err)
	}
	s.ExpectEvents("key OemBackslash", "char 60", "key ShiftKey", "key OemBackslash", "char 62")

	s.ClearEvents()
	if err := c.SendKeyboardExtended(0x38, true, true); err != nil { // Right Alt, AltGr
		t.Fatal(err)
	}
	tap(t, c, 0x11) // W
	if err := c.SendKeyboardExtended(0x38, false, true); err != nil {
		t.Fatal(err)
	}
	// Windows presses Ctrl itself for a layout's AltGr.
	s.ExpectEvents("key ControlKey", "key Menu", "key W", "char 124")

	s.ClearEvents()
	if err := c.SendPause(); err != nil {
		t.Fatal(err)
	}
	s.ExpectEvents("key Pause")

	s.ClearEvents()
	if err := c.SendKeyboard(0x1D, true); err != nil { // Left Ctrl
		t.Fatal(err)
	}
	for _, pressed := range []bool{true, false} {
		if err := c.SendKeyboardExtended(0x46, pressed, true); err != nil { // Break
			t.Fatal(err)
		}
	}
	if err := c.SendKeyboard(0x1D, false); err != nil {
		t.Fatal(err)
	}
	// Windows makes Ctrl+Break the key Cancel and the character Ctrl+C types.
	s.ExpectEvents("key ControlKey", "key Cancel", "char 3")
}

// TestWindowsLockKeys sends the lock keys' states and checks what A and
// the numpad's 1 then type, and what a new process in the session reads.
// Windows applies a state that differs from the session's by pressing
// that lock key itself, which the event window sees as a key.
func TestWindowsLockKeys(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	windowsEvents(t, s, c, "en-US")
	// Whatever the session's lock keys were, they are off after this.
	if err := c.SendLockKeys(0); err != nil {
		t.Fatal(err)
	}
	tap(t, c, 0x1E) // A
	wintest.Eventually(t, func() string {
		if got := s.Events(); !slices.Contains(got, "char 97") {
			return "with the lock keys off A typed " + strings.Join(got, ", ") + "; want char 97"
		}
		return ""
	})
	var before LockKeys
	for _, tt := range []struct {
		keys  LockKeys
		typed []string
		locks string // Caps Lock, then Num Lock
	}{
		{CapsLock | NumLock, []string{"key A", "char 65", "key NumPad1", "char 49"}, "true true"},
		{NumLock, []string{"key A", "char 97", "key NumPad1", "char 49"}, "false true"},
		{CapsLock, []string{"key A", "char 65", "key End"}, "true false"},
		{0, []string{"key A", "char 97", "key End"}, "false false"},
	} {
		var want []string
		if (tt.keys^before)&CapsLock != 0 {
			want = append(want, "key Capital")
		}
		if (tt.keys^before)&NumLock != 0 {
			want = append(want, "key NumLock")
		}
		before = tt.keys
		s.ClearEvents()
		if err := c.SendLockKeys(tt.keys); err != nil {
			t.Fatal(err)
		}
		tap(t, c, 0x1E) // A
		tap(t, c, 0x4F) // the numpad's 1, End without Num Lock
		s.ExpectEvents(append(want, tt.typed...)...)
		if got := s.Locks(); got != tt.locks {
			t.Errorf("after lock keys %#x Caps Lock and Num Lock are %s in the session, want %s", byte(tt.keys), got, tt.locks)
		}
	}
}

// offerText puts text on the client's clipboard and waits until the
// session's clipboard holds it, which also shows that the clipboard
// channel runs. A copy made in the session before then is lost: the
// client starts the channel with its format list, empty while nothing is
// copied, and Windows empties the session's clipboard for it, as it does
// for FreeRDP's client.
func offerText(t *testing.T, s *wintest.Server, c *Client, text string) {
	t.Helper()
	if err := c.SetClipboard(text); err != nil {
		t.Fatal(err)
	}
	wintest.Eventually(t, func() string {
		out, err := s.Clipboard()
		if err != nil || out != text {
			return fmt.Sprintf("the session's clipboard holds %q, %v; want %q", out, err, text)
		}
		return ""
	})
}

// TestWindowsClipboard copies text both ways: text offered by the client
// is what the session's clipboard holds, and text copied in the session
// reaches the client.
func TestWindowsClipboard(t *testing.T) {
	s := wintest.Start(t)
	texts := make(chan string, 4)
	c := windowsClient(t, s, func(c *Client) {
		c.OnClipboardText(func(text string) { texts <- text })
		c.OnClipboardUpdate(func(hasText, _ bool) {
			if hasText {
				_ = c.RequestClipboard()
			}
		})
	})
	offerText(t, s, c, "from gopher-rdp, žabe")

	s.Copy("from Windows, čebela")
	deadline := time.After(wintest.Wait)
	for {
		select {
		case text := <-texts:
			if text == "from Windows, čebela" {
				return
			}
			t.Logf("the client received %q first", text)
		case <-deadline:
			t.Fatal("the session's copy did not reach the client")
		}
	}
}

// TestWindowsClipboardFromSession copies text in the session for a client
// that has copied nothing: it reaches the client. Windows announces the
// session's copies only once it has the client's first format list, and
// loses what was copied before, so the test copies until a copy made
// after that list arrives.
func TestWindowsClipboardFromSession(t *testing.T) {
	s := wintest.Start(t)
	texts := make(chan string, 64)
	windowsClient(t, s, func(c *Client) {
		c.OnClipboardText(func(text string) { texts <- text })
		c.OnClipboardUpdate(func(hasText, _ bool) {
			if hasText {
				_ = c.RequestClipboard()
			}
		})
	})
	const copied = "copied in the session, čebela "
	deadline := time.Now().Add(wintest.Wait)
	for i := 0; time.Now().Before(deadline); i++ {
		s.Copy(copied + strconv.Itoa(i))
		select {
		case text := <-texts:
			if !strings.HasPrefix(text, copied) {
				t.Fatalf("the client received %q", text)
			}
			return
		case <-time.After(time.Second):
		}
	}
	t.Fatal("no copy made in the session reached a client that had copied nothing")
}

// TestWindowsClipboardImage copies a bitmap in the session whose pixels'
// fourth bytes are 0, as Windows' screenshots are: it reaches the client
// as an opaque PNG of the same color.
func TestWindowsClipboardImage(t *testing.T) {
	s := wintest.Start(t)
	images := make(chan []byte, 2)
	c := windowsClient(t, s, func(c *Client) {
		c.OnClipboardImage(func(data []byte) { images <- data })
		c.OnClipboardUpdate(func(_, hasImage bool) {
			if hasImage {
				_ = c.RequestClipboardImage()
			}
		})
	})
	offerText(t, s, c, "before the image")
	want := color.RGBA{0x20, 0x80, 0xE0, 0xFF}
	s.CopyImage(xrdptest.BMP(4, 3, want)[14:]) // without the BMP file header
	select {
	case data := <-images:
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != 4 || b.Dy() != 3 {
			t.Fatalf("the image is %v, want 4x3", b)
		}
		for y := range 3 {
			for x := range 4 {
				if got := color.RGBAModel.Convert(img.At(x, y)); got != want {
					t.Fatalf("pixel (%d, %d) is %v, want %v", x, y, got, want)
				}
			}
		}
	case <-time.After(wintest.Wait):
		t.Fatal("the session's image did not reach the client")
	}
}

// TestWindowsWheel turns the wheel over the event window, by one click
// and by several, and checks the rotation Windows reports: 120 a click,
// positive up and to the right.
func TestWindowsWheel(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	windowsEvents(t, s, c, "en-US")
	for _, turn := range []struct {
		clicks     int
		horizontal bool
		kind       string
	}{{1, false, "wheel"}, {-1, false, "wheel"}, {5, false, "wheel"}, {-6, false, "wheel"},
		{-1, true, "hwheel"}, {3, true, "hwheel"}} {
		s.ClearEvents()
		if err := c.SendMouseWheel(200, 150, turn.clicks, turn.horizontal); err != nil {
			t.Fatalf("turning the wheel by %d, horizontal %v: %v", turn.clicks, turn.horizontal, err)
		}
		s.ExpectTurn(turn.kind, 120*turn.clicks)
	}
}

// sideClick presses and releases a side button at a desktop position.
func sideClick(t *testing.T, c *Client, x, y int, button uint16) {
	t.Helper()
	if err := c.SendMouse(x, y, pdu.PtrFlagsMove); err != nil {
		t.Fatal(err)
	}
	for _, down := range []uint16{pdu.PtrXFlagsDown, 0} {
		if err := c.SendMouseX(x, y, button|down); err != nil {
			t.Fatalf("SendMouseX %#04x: %v", button|down, err)
		}
	}
}

// TestWindowsReconnect requires NLA for both sign-ins. Verify a real
// Explorer window responds on each side of the connection loss.
func TestWindowsReconnect(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, func(c *Client) {
		c.opts.AutoReconnect, c.opts.MaxReconnectAttempts = true, 1
	})
	s.CheckExplorerHistory(func() { click(t, c, 530, 330) }, func() {
		sideClick(t, c, 530, 330, pdu.PtrXFlagsButton1)
	}, func() {
		interruptDesktop(t, c)
		s.WaitSession()
		sideClick(t, c, 530, 330, pdu.PtrXFlagsButton2)
	})
}

// TestWindowsBackForward presses the back and forward buttons over the
// event window: Windows reports them as its first and second X buttons.
func TestWindowsBackForward(t *testing.T) {
	s := wintest.Start(t)
	c := windowsClient(t, s, nil)
	windowsEvents(t, s, c, "en-US")
	for _, button := range []uint16{pdu.PtrXFlagsButton1, pdu.PtrXFlagsButton2} {
		sideClick(t, c, 200, 150, button)
	}
	s.ExpectEvents("button XButton1 200 150", "release XButton1 200 150",
		"button XButton2 200 150", "release XButton2 200 150")
}
