package rdp

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

// xrdpWait bounds the waits for the xrdp session to act on input.
const xrdpWait = 10 * time.Second

// xrdpClient signs the test user in to an xrdp container at 800x600 and
// waits for the test session. setup sets callbacks before the client
// connects.
func xrdpClient(t *testing.T, s *xrdptest.Server, setup func(*Client)) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: s.Host, Port: s.Port, Username: xrdptest.User, Password: s.Password,
		Width: 800, Height: 600, Depth: 32, Clipboard: true})
	if err != nil {
		t.Fatal(err)
	}
	// Drawing orders reach the framebuffer only with a bitmap callback,
	// which every viewer sets.
	c.OnBitmap(func(*BitmapUpdate) {})
	if setup != nil {
		setup(c)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("connecting to xrdp: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s.WaitSession()
	return c
}

// eventually polls check until it returns "" or xrdpWait passes, and then
// fails the test with check's last report.
func eventually(t *testing.T, check func() string) {
	t.Helper()
	deadline := time.Now().Add(xrdpWait)
	for {
		report := check()
		if report == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(report)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pressNames returns the session's key and button presses as strings.
func pressNames(s *xrdptest.Server) []string {
	presses := s.Presses()
	names := make([]string, 0, len(presses))
	for _, e := range presses {
		names = append(names, e.String())
	}
	return names
}

// expectPresses waits until the session has received exactly want.
func expectPresses(t *testing.T, s *xrdptest.Server, want ...string) {
	t.Helper()
	eventually(t, func() string {
		if got := pressNames(s); !slices.Equal(got, want) {
			return "the session received " + strings.Join(got, ", ") + "; want " + strings.Join(want, ", ")
		}
		return ""
	})
}

// tap presses and releases a scancode.
func tap(t *testing.T, c *Client, scancode uint16) {
	t.Helper()
	for _, pressed := range []bool{true, false} {
		if err := c.SendKeyboard(scancode, pressed); err != nil {
			t.Fatal(err)
		}
	}
}

// TestXrdpDraws checks that the session's red desktop reaches the
// client's framebuffer: the test window covers only the top left
// 400x300 pixels.
func TestXrdpDraws(t *testing.T) {
	s := xrdptest.Start(t)
	c := xrdpClient(t, s, nil)
	eventually(t, func() string {
		pix, w, h := c.FramebufferTopDown()
		if w != 800 || h != 600 {
			return "no 800x600 framebuffer yet"
		}
		at := (500*w + 700) * 4
		if r, g, b := pix[at], pix[at+1], pix[at+2]; r != 0xff || g != 0 || b != 0 {
			return fmt.Sprintf("the desktop at (700, 500) is #%02x%02x%02x, want red", r, g, b)
		}
		return ""
	})
}

// TestXrdpKeyboard types scancodes and checks the key symbols X made of
// them: with the US layout, A and the ISO key left of Z (scancode 0x56,
// which types < and >); with the Slovenian one, that key and AltGr+W,
// which types |; and Pause's sequence.
func TestXrdpKeyboard(t *testing.T) {
	s := xrdptest.Start(t)
	c := xrdpClient(t, s, nil)
	tap(t, c, 0x1E)
	tap(t, c, 0x56)
	expectPresses(t, s, "key a", "key less")

	s.ClearPresses()
	s.MustExec("setxkbmap si")
	tap(t, c, 0x56)
	if err := c.SendKeyboard(0x2A, true); err != nil { // Left Shift
		t.Fatal(err)
	}
	tap(t, c, 0x56)
	if err := c.SendKeyboard(0x2A, false); err != nil {
		t.Fatal(err)
	}
	if err := c.SendKeyboardExtended(0x38, true, true); err != nil { // Right Alt, AltGr
		t.Fatal(err)
	}
	tap(t, c, 0x11) // W
	if err := c.SendKeyboardExtended(0x38, false, true); err != nil {
		t.Fatal(err)
	}
	if err := c.SendPause(); err != nil {
		t.Fatal(err)
	}
	expectPresses(t, s, "key less", "key Shift_L", "key greater", "key ISO_Level3_Shift", "key bar", "key Pause")
}

// TestXrdpLockKeys sends the lock keys' states and checks X's indicators.
func TestXrdpLockKeys(t *testing.T) {
	s := xrdptest.Start(t)
	c := xrdpClient(t, s, nil)
	for _, tt := range []struct {
		keys      LockKeys
		caps, num string
	}{
		{CapsLock | NumLock, "on", "on"},
		{NumLock, "off", "on"},
		{0, "off", "off"},
	} {
		if err := c.SendLockKeys(tt.keys); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() string {
			out := s.MustExec("xset q")
			if !strings.Contains(out, "Caps Lock:   "+tt.caps) || !strings.Contains(out, "Num Lock:    "+tt.num) {
				return fmt.Sprintf("after lock keys %#x xset reports:\n%s", byte(tt.keys), out)
			}
			return ""
		})
	}
}

// TestXrdpClipboard copies text both ways: text offered by the client is
// what xclip reads in the session, and text copied with xclip in the
// session reaches the client.
func TestXrdpClipboard(t *testing.T) {
	s := xrdptest.Start(t)
	texts := make(chan string, 4)
	c := xrdpClient(t, s, func(c *Client) {
		c.OnClipboardText(func(text string) { texts <- text })
		c.OnClipboardUpdate(func(hasText, _ bool) {
			if hasText {
				_ = c.RequestClipboard()
			}
		})
	})
	if err := c.SetClipboard("from gopher-rdp, žabe"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() string {
		out, err := s.Exec("xclip -selection clipboard -o")
		if err != nil || out != "from gopher-rdp, žabe" {
			return "xclip in the session read " + out
		}
		return ""
	})

	s.MustExec("printf %s 'from xrdp, čebela' | xclip -selection clipboard -i >/dev/null 2>&1")
	select {
	case text := <-texts:
		if text != "from xrdp, čebela" {
			t.Errorf("the client received %q from the session", text)
		}
	case <-time.After(xrdpWait):
		t.Fatal("the session's copy did not reach the client")
	}
}

// TestXrdpWheel turns the wheel over the test window and checks X's
// wheel buttons: 4 up, 5 down, 6 left and 7 right, one press a click.
// xorgxrdp 0.10.2 holds back the first click after the vertical
// direction changes and sends it with a later one, so each vertical
// direction gets a session of its own; sideways it shows no delay.
func TestXrdpWheel(t *testing.T) {
	type turn struct {
		clicks     int
		horizontal bool
	}
	for _, tt := range []struct {
		name  string
		turns []turn
		want  []string
	}{
		{"up and sideways", []turn{{3, false}, {-1, true}, {1, true}},
			[]string{"button 4", "button 4", "button 4", "button 6", "button 7"}},
		{"down", []turn{{-2, false}}, []string{"button 5", "button 5"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := xrdptest.Start(t)
			c := xrdpClient(t, s, nil)
			if err := c.SendMouse(100, 100, 0x0800); err != nil { // PTRFLAGS_MOVE
				t.Fatal(err)
			}
			for _, w := range tt.turns {
				if err := c.SendMouseWheel(100, 100, w.clicks, w.horizontal); err != nil {
					t.Fatal(err)
				}
			}
			expectPresses(t, s, tt.want...)
		})
	}
}

// TestXrdpBackForward presses the back and forward buttons over the test
// window: X reports them as buttons 8 and 9.
func TestXrdpBackForward(t *testing.T) {
	s := xrdptest.Start(t)
	c := xrdpClient(t, s, nil)
	if err := c.SendMouse(100, 100, 0x0800); err != nil { // PTRFLAGS_MOVE
		t.Fatal(err)
	}
	for _, button := range []uint16{0x0001, 0x0002} { // PTRXFLAGS_BUTTON1, back, and 2, forward
		for _, down := range []uint16{0x8000, 0} { // PTRXFLAGS_DOWN, then the release
			if err := c.SendMouseX(100, 100, button|down); err != nil {
				t.Fatalf("SendMouseX %#04x: %v", button|down, err)
			}
		}
	}
	expectPresses(t, s, "button 8", "button 9")
}
