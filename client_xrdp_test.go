package rdp

import (
	"bytes"
	"errors"
	"fmt"
	"image/color"
	"image/png"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/xrdptest"
)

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
	xrdptest.Eventually(t, func() string {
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
	s.ExpectPresses("key a", "key less")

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
	s.ExpectPresses("key less", "key Shift_L", "key greater", "key ISO_Level3_Shift", "key bar", "key Pause")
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
		xrdptest.Eventually(t, func() string {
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
	xrdptest.Eventually(t, func() string {
		out, err := s.Clipboard()
		if err != nil || out != "from gopher-rdp, žabe" {
			return "xclip in the session read " + out
		}
		return ""
	})

	s.Copy("from xrdp, čebela")
	select {
	case text := <-texts:
		if text != "from xrdp, čebela" {
			t.Errorf("the client received %q from the session", text)
		}
	case <-time.After(xrdptest.Wait):
		t.Fatal("the session's copy did not reach the client")
	}
}

// TestXrdpClipboardImage copies a BMP in the session whose pixels' fourth
// bytes are 0, as Windows' screenshots are: it reaches the client as an
// opaque PNG of the same color.
func TestXrdpClipboardImage(t *testing.T) {
	s := xrdptest.Start(t)
	images := make(chan []byte, 2)
	xrdpClient(t, s, func(c *Client) {
		c.OnClipboardImage(func(data []byte) { images <- data })
		c.OnClipboardUpdate(func(_, hasImage bool) {
			if hasImage {
				_ = c.RequestClipboardImage()
			}
		})
	})
	want := color.RGBA{0x20, 0x80, 0xE0, 0xFF}
	s.CopyImage(xrdptest.BMP(4, 3, want))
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
	case <-time.After(xrdptest.Wait):
		t.Fatal("the session's image did not reach the client")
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
			s.ExpectPresses(tt.want...)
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
	s.ExpectPresses("button 8", "button 9")
}

// TestXrdpPointerAlpha sets an ARGB cursor of opaque white, red and black
// squares and a half-transparent black one on the session's root window
// and moves the pointer over it. xrdp 0.10.1 sends it as a 32-bit pointer
// with an AND mask of zeros, and its transparent pixels, inside the
// cursor's 16×16 and around it in the larger shape xrdp sends, must stay
// transparent.
func TestXrdpPointerAlpha(t *testing.T) {
	s := xrdptest.Start(t)
	shapes := make(chan PointerUpdate, 16)
	c := xrdpClient(t, s, func(c *Client) {
		c.OnPointer(func(u *PointerUpdate) {
			// The session's other cursors have other hotspots.
			if u.Type == PointerShape && u.HotSpotX == 1 && u.HotSpotY == 2 {
				shapes <- *u
			}
		})
	})
	squares := []uint32{0xFFFFFFFF, 0xFFFF0000, 0x80000000, 0xFF000000}
	argb := make([]uint32, 16*16)
	for y := range 8 {
		for x := range 8 {
			argb[y*16+x] = squares[y/4*2+x/4]
		}
	}
	s.SetRootCursor(xrdptest.Xcursor(16, 1, 2, argb), 16)
	if err := c.SendMouse(600, 450, 0x0800); err != nil { // PTRFLAGS_MOVE, off the event log's window
		t.Fatal(err)
	}
	var u PointerUpdate
	select {
	case u = <-shapes:
	case <-time.After(xrdptest.Wait):
		t.Fatal("no pointer with the cursor's hotspot came")
	}
	w, h := int(u.Width), int(u.Height)
	if w <= 20 || h <= 20 {
		t.Fatalf("the pointer is %dx%d, want it larger than the cursor's 16x16, as xrdp sent it", w, h)
	}
	for _, p := range []struct {
		x, y int
		want [4]byte // RGBA
		what string
	}{
		{1, 1, [4]byte{0xFF, 0xFF, 0xFF, 0xFF}, "opaque white"},
		{5, 1, [4]byte{0xFF, 0, 0, 0xFF}, "opaque red"},
		{1, 5, [4]byte{0, 0, 0, 0x80}, "half-transparent black"},
		{5, 5, [4]byte{0, 0, 0, 0xFF}, "opaque black"},
		{12, 12, [4]byte{}, "transparent, in the cursor"},
		{20, 20, [4]byte{}, "transparent, around the cursor"},
	} {
		i := (p.y*w + p.x) * 4
		if got := [4]byte(u.Data[i : i+4]); got != p.want {
			t.Errorf("pixel (%d, %d), %s, is %x, want %x", p.x, p.y, p.what, got, p.want)
		}
	}
}

// TestXrdpRequireTLS connects with RequireTLS and a verifier to xrdp, which
// offers TLS without NLA. After xrdp is set to Standard RDP Security alone,
// that client is refused, while one without either option still connects.
func TestXrdpRequireTLS(t *testing.T) {
	s := xrdptest.Start(t)
	connect := func(secure bool) (verified int, err error) {
		opts := DefaultOptions()
		opts.Host, opts.Port = s.Host, s.Port
		opts.Username, opts.Password = xrdptest.User, s.Password
		if secure {
			opts.RequireTLS = true
			opts.VerifyPeerCertificate = func(certs [][]byte) error {
				verified += len(certs)
				return nil
			}
		}
		c, err := NewClient(opts)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return verified, c.Connect()
	}
	if _, err := connect(true); err != nil {
		t.Fatalf("with TLS: %v", err)
	}
	s.Set("security_layer", "rdp")
	if verified, err := connect(true); !errors.Is(err, errTLSRequired) || verified != 0 {
		t.Errorf("without TLS: %v after %d certificates, want a refusal", err, verified)
	}
	if _, err := connect(false); err != nil {
		t.Errorf("control in the old mode: %v", err)
	}
}

// TestXrdpRequestedProtocols checks that xrdp repeats the client's security
// request, and that the client warns when it was changed on the way to it.
func TestXrdpRequestedProtocols(t *testing.T) {
	s := xrdptest.Start(t)
	checkRequestWarnings(t, net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), xrdptest.User, s.Password)
}
