//go:build gui

package gui

import (
	"fmt"
	"image"
	"image/color"
	"os"
	"strconv"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"golang.org/x/image/font"
)

// Connection form window test settings.
const (
	// formWindowTitle matches the window title while the form is shown.
	formWindowTitle = `^Connect - gopher-rdp$`
	// formTestW is the form window's width in pixels.
	formTestW = 1024
	// formTestH is the form window's height in pixels.
	formTestH = 640
	// formTestUser is the user name the form child starts with.
	formTestUser = "alice"
	// formTestHost is the computer the succeeding form child starts with.
	formTestHost = "server.example"
	// msgFormConnect carries a form submission's options, as text, from
	// the form child to the test.
	msgFormConnect byte = 0x40
	// inputHold is how long a key or button stays down, so that the
	// window's 60 Hz loop sees both the press and the release.
	inputHold = 50 * time.Millisecond
)

// runFormChild runs the connection form for the form window tests and
// returns the exit status. Each submission reports its options on
// stdout. Without succeed it then fails, so the form stays open; with
// succeed it returns a client that never connects, whose session shows a
// black screen.
func runFormChild(succeed bool) int {
	attempts := 0
	connect := func(o *rdp.Options) (*rdp.Client, error) {
		attempts++
		report := fmt.Sprintf("%s %d %s %s %s %dx%d", o.Host, o.Port,
			o.Username, o.Domain, o.Password, o.Width, o.Height)
		if err := WriteMsg(os.Stdout, msgFormConnect, []byte(report)); err != nil {
			return nil, err
		}
		if succeed {
			return rdp.NewClient(o)
		}
		return nil, fmt.Errorf("test server refused attempt %d", attempts)
	}
	opts := &rdp.Options{Username: formTestUser}
	if succeed {
		opts.Host = formTestHost
	}
	if _, err := RunForm(opts, formTestW, formTestH, connect); err != nil {
		fmt.Fprintln(os.Stderr, "connection form:", err)
		return 1
	}
	return 0
}

// TestConnectFormWindow opens the connection form on the X display and
// fills it in with the keyboard and mouse: it types over a prefilled
// field it tabbed into, clicks into an empty field, retries after a
// failed attempt with Ctrl+A over the domain and Shift+Tab back to the
// password, inserts text where it clicks, and replaces a field's text
// after a double click. It checks the submitted
// values, the error and Escape. It runs only through
// scripts/gui-window-test.sh, which provides a private Xvfb display.
func TestConnectFormWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowFormEnv+"=1")
	c.window = c.findWindow(formWindowTitle)

	size := image.Pt(formTestW, formTestH)
	f := newConnectForm(&rdp.Options{Username: formTestUser})
	l := layoutForm(f, testFaces(t), size, 1)
	c.waitPixels(size, []pixelWant{
		edgeWant(l.fields[focusComputer], formAccent),
		edgeWant(l.fields[focusUser], formBorder),
	})

	c.focus()
	// Backspace, Tab, Enter and Escape also work as quick taps.
	c.typeText("server.example:3390x")
	c.quickKey("BackSpace")
	time.Sleep(inputHold)
	c.quickKey("Tab")
	time.Sleep(inputHold)
	c.typeText("bob")
	c.tapKey("Tab")
	c.typeText("s3cret")
	c.clickAt(center(l.fields[focusDomain]))
	c.typeText("CORP")
	c.quickKey("Return")
	c.expectSubmission("server.example 3390 bob CORP s3cret 1024x640")

	f.err = "Connection failed: Test server refused attempt 1."
	f.focus = focusDomain
	l = layoutForm(f, testFaces(t), size, 1)
	c.waitPixels(size, []pixelWant{
		{l.msgBox.Min.X + 1, l.msgBox.Min.Y + 1, color.NRGBA(formError)},
		edgeWant(l.fields[focusDomain], formAccent),
	})

	c.tapKey("ctrl+a")
	c.typeText("ACME")
	c.tapKey("shift+Tab")
	c.typeText("n3w")
	f.setValue(focusComputer, "server.example:3390")
	at := textOrigin(&f.fields[focusComputer], l.fields[focusComputer], &l, testFaces(t).text) +
		font.MeasureString(testFaces(t).text, "server").Round()
	c.clickAt(image.Pt(at, center(l.fields[focusComputer]).Y))
	c.typeText("-x")
	c.doubleClickAt(center(l.fields[focusUser]))
	c.typeText("carol")
	c.tapKey("Return")
	c.expectSubmission("server-x.example 3390 carol ACME n3w 1024x640")

	c.quickKey("Escape")
	if err := c.wait(); err != nil {
		c.t.Fatalf("after Escape: %v", err)
	}
}

// TestConnectFormSuccessWindow submits the connection form to a stand-in
// that succeeds. It checks that the form shows the connection for the
// session delay before the session replaces it, then uses Right Ctrl+F4.
// It runs only through scripts/gui-window-test.sh.
func TestConnectFormSuccessWindow(t *testing.T) {
	requireWindowTest(t)
	c := startTestProcess(t, windowFormEnv+"=succeed")
	c.window = c.findWindow(formWindowTitle)

	size := image.Pt(formTestW, formTestH)
	f := newConnectForm(&rdp.Options{Host: formTestHost, Username: formTestUser})
	l := layoutForm(f, testFaces(t), size, 1)
	c.waitPixels(size, []pixelWant{edgeWant(l.fields[focusPassword], formAccent)})

	c.focus()
	c.typeText("pw")
	// The window submits on the key press, so the delay starts after this.
	pressed := time.Now()
	c.tapKey("Return")
	c.expectSubmission("server.example 3389 alice  pw 1024x640")

	f.busy = true
	f.connected = true
	f.status = "Connected to server.example."
	l = layoutForm(f, testFaces(t), size, 1)
	c.waitPixels(size, []pixelWant{
		{l.msgBox.Min.X + 1, l.msgBox.Min.Y + 1, color.NRGBA(formSuccess)},
	})
	if got := c.run("getwindowname", c.window); got != formTitleBar {
		c.t.Fatalf("window title %q while the success notice shows, want %q", got, formTitleBar)
	}

	deadline := pressed.Add(sessionDelay + msgTimeout)
	for c.run("getwindowname", c.window) != "gopher-rdp" {
		if time.Now().After(deadline) {
			c.t.Fatal("the session did not replace the form")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if elapsed := time.Since(pressed); elapsed < sessionDelay {
		c.t.Fatalf("the session replaced the form %v after Enter, before the %v delay",
			elapsed, sessionDelay)
	}
	mid := center(l.panel)
	c.waitPixels(size, []pixelWant{{mid.X, mid.Y, black}})

	c.disconnect(false)
}

// expectSubmission checks the options of the form's next submission.
func (c *windowChild) expectSubmission(want string) {
	c.t.Helper()
	got, err := c.poll(msgFormConnect)
	if err != nil {
		c.t.Fatal(err)
	}
	if string(got) != want {
		c.t.Fatalf("submitted %q, want %q", got, want)
	}
}

// typeText types text into the focused window. It then waits, because
// the window counts a key pressed and released within one tick as down
// for that tick: a Tab right after a capital letter would arrive with
// Shift still down.
func (c *windowChild) typeText(text string) {
	c.t.Helper()
	c.run("type", "--delay", "20", "--", text)
	time.Sleep(inputHold)
}

// tapKey presses and releases a key in the focused window.
func (c *windowChild) tapKey(key string) {
	c.t.Helper()
	c.run("keydown", key)
	time.Sleep(inputHold)
	c.run("keyup", key)
	time.Sleep(inputHold)
}

// clickAt clicks the left button at a point in the child's window.
func (c *windowChild) clickAt(p image.Point) {
	c.t.Helper()
	c.run("mousemove", "--window", c.window, strconv.Itoa(p.X), strconv.Itoa(p.Y))
	time.Sleep(inputHold)
	c.run("mousedown", "1")
	time.Sleep(inputHold)
	c.run("mouseup", "1")
	time.Sleep(inputHold)
}

// doubleClickAt double-clicks the left button at a point in the child's
// window, holding each press long enough for the window to see it.
func (c *windowChild) doubleClickAt(p image.Point) {
	c.t.Helper()
	c.run("mousemove", "--window", c.window, strconv.Itoa(p.X), strconv.Itoa(p.Y))
	time.Sleep(inputHold)
	for range 2 {
		c.run("mousedown", "1")
		time.Sleep(inputHold)
		c.run("mouseup", "1")
		time.Sleep(inputHold)
	}
}

// edgeWant expects colour c in the middle of r's top edge.
func edgeWant(r image.Rectangle, c color.RGBA) pixelWant {
	return pixelWant{(r.Min.X + r.Max.X) / 2, r.Min.Y, color.NRGBA(c)}
}

// center returns the middle of r.
func center(r image.Rectangle) image.Point {
	return r.Min.Add(r.Max).Div(2)
}
