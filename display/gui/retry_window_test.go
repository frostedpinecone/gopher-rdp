//go:build gui

package gui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// windowRetryEnv makes the test binary connect to the port on 127.0.0.1
// that it names and run the viewer with Retry.
const windowRetryEnv = "GOPHER_RDP_WINDOW_TEST_RETRY"

// runRetryChild runs the viewer for TestRetryWindow and returns the exit
// status.
func runRetryChild(port string) int {
	n, err := strconv.Atoi(port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "retry viewer:", err)
		return 1
	}
	opts := &rdp.Options{Host: "127.0.0.1", Port: n, Username: "test", Width: sessionTestW, Height: sessionTestH, NoDPR: true}
	client, err := rdp.NewClient(opts)
	if err == nil {
		err = client.Connect()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "retry viewer:", err)
		return 1
	}
	last := client
	err = Run(client, opts, sessionTestW, sessionTestH, AllowRetry(func(c *rdp.Client) { last = c }))
	if err != nil {
		fmt.Fprintln(os.Stderr, "retry viewer:", err)
		return 1
	}
	select {
	case <-last.SessionDone():
		return 0
	default:
		fmt.Fprintln(os.Stderr, "retry viewer: the last session is still open")
		return 1
	}
}

// TestRetryWindow loses the session of a real viewer window. Tab and Enter
// press Retry, first in vain and then with success: the same window draws
// the new session and sends it keys, at the size the window has by then.
// A logoff leaves only OK, which closes the window. With
// GOPHER_RDP_SCREENSHOTS naming a directory it saves pictures there. It
// runs only through scripts/gui-window-test.sh.
func TestRetryWindow(t *testing.T) {
	requireWindowTest(t)
	srv := rdptest.Listen(t)
	proxy := rdptest.NewProxy(t, srv)
	c := startTestProcess(t, windowRetryEnv+"="+strconv.Itoa(proxy.Port()))
	first := srv.Next(t, 2*msgTimeout)
	c.window = c.findWindow(`^gopher-rdp$`)
	c.focus()
	size := image.Pt(sessionTestW, sessionTestH)
	draw := func(s *rdptest.Session, lo, hi byte) {
		t.Helper()
		if _, err := s.TLS.Write(screenBitmaps(lo, hi, 5)); err != nil {
			t.Fatal(err)
		}
	}
	draw(first, 0xFF, 0xFF)
	c.waitPixels(size, []pixelWant{{5, 0, white}})

	proxy.Set(rdptest.ProxyRefuse)
	if err := first.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	c.waitNearPixels(size, []pixelWant{{5, 0, dimmedWhite}}, 2)
	c.saveScreenshot("retry-lost")
	time.Sleep(2 * dialogKeyGrace)
	c.tapKey("Tab")
	c.tapKey("Return")
	select {
	case <-proxy.Lost:
	case <-time.After(msgTimeout):
		t.Fatal("Tab and Enter did not press Retry")
	}
	time.Sleep(2 * dialogKeyGrace)
	c.saveScreenshot("retry-failed")

	proxy.Set(rdptest.ProxyForward)
	c.tapKey("Tab")
	c.tapKey("Return")
	second := srv.Next(t, msgTimeout)
	c.waitPixels(size, []pixelWant{{5, 0, color.NRGBA{A: 0xFF}}})
	draw(second, 0xE0, 0x07)
	c.waitPixels(size, []pixelWant{{5, 0, green}})
	c.tapKey("a")
	c.expectServerKey(second, 0x1E)

	if _, err := second.TLS.Write(rdptest.ShareData(pdu.PDUType2SetErrorInfo, 0, le16(0x0C, 0))); err != nil {
		t.Fatal(err)
	}
	if err := second.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	c.waitNearPixels(size, []pixelWant{{5, 0, color.NRGBA{0, 95, 0, 0xFF}}}, 2)
	c.saveScreenshot("retry-signed-out")
	time.Sleep(2 * dialogKeyGrace)
	c.tapKey("Tab") // has nowhere to go
	c.tapKey("Return")
	c.expectQuietExit()
}

// expectServerKey reads what the viewer sends on s until a press of the
// scancode.
func (c *windowChild) expectServerKey(s *rdptest.Session, scancode uint16) {
	c.t.Helper()
	if err := s.Raw.SetReadDeadline(time.Now().Add(msgTimeout)); err != nil {
		c.t.Fatal(err)
	}
	press := le16(4, 0, scancode, 0) // INPUT_EVENT_SCANCODE, no flags
	for {
		packet, err := rdptest.ReadTPKT(s.TLS)
		if err != nil {
			c.t.Fatalf("waiting for key %#x: %v", scancode, err)
		}
		if bytes.Contains(packet, press) {
			return
		}
	}
}

// saveScreenshot saves the window's picture if a directory for it is set.
func (c *windowChild) saveScreenshot(name string) {
	c.t.Helper()
	dir := os.Getenv("GOPHER_RDP_SCREENSHOTS")
	if dir == "" {
		return
	}
	file := dir + "/" + name + ".png"
	if out, err := exec.CommandContext(c.t.Context(), "import", "-window", c.window, file).CombinedOutput(); err != nil {
		c.t.Errorf("saving %s: %v: %s", file, err, out)
	}
}
