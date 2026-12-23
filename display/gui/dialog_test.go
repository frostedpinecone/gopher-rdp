//go:build gui

package gui

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"slices"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"golang.org/x/image/font"
)

// errTestLogoff is the error a server logoff ends a session with.
var errTestLogoff = fmt.Errorf("%w: server error info: 0x0000000C (ERRINFO_LOGOFF_BY_USER)", rdp.ErrDisconnected)

// TestDialogReconnectingText checks what the reconnecting dialog says
// before an attempt, while an attempt waits and while it dials, with and
// without a limit on the attempts.
func TestDialogReconnectingText(t *testing.T) {
	start := time.Now()
	lost := errors.New("read tcp: connection reset by peer")
	for _, tc := range []struct {
		name     string
		attempt  *rdp.ReconnectAttempt
		at       time.Duration // after the dialog's start
		shown    bool
		body     []string
		detail   string
		progress string
	}{
		{name: "no attempt yet", at: dialogDelay - time.Millisecond},
		{name: "no attempt for a while", at: dialogDelay, shown: true,
			body: []string{"Restoring the connection to the remote computer…"}},
		{name: "waiting", attempt: &rdp.ReconnectAttempt{Number: 2, Limit: 5, Delay: 2500 * time.Millisecond, Err: lost},
			shown: true, progress: "Trying again in 3 seconds (attempt 2 of 5).",
			detail: "Read tcp: connection reset by peer."},
		{name: "last second", attempt: &rdp.ReconnectAttempt{Number: 1, Limit: 3, Delay: time.Second},
			at: time.Millisecond, shown: true, progress: "Trying again in 1 second (attempt 1 of 3)."},
		{name: "dialing", attempt: &rdp.ReconnectAttempt{Number: 4, Delay: time.Second, Err: lost},
			at: time.Second, shown: true, progress: "Connecting again (attempt 4)…",
			detail: "Read tcp: connection reset by peer."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d sessionDialog
			d.reconnecting(start)
			if tc.attempt != nil {
				d.attempted(*tc.attempt, start)
				tc.body = []string{"The connection to the remote computer was lost.", tc.progress}
			}
			c, shown := d.content(start.Add(tc.at))
			if shown != tc.shown {
				t.Fatalf("shown %t, want %t", shown, tc.shown)
			}
			if !shown {
				return
			}
			if c.title != "Reconnecting" || !slices.Equal(c.body, tc.body) || c.detail != tc.detail {
				t.Errorf("dialog says %q %q %q, want %q %q", c.title, c.body, c.detail, tc.body, tc.detail)
			}
			if !slices.Equal(c.buttons, []string{"Cancel"}) || c.focus != -1 || c.hasDefault {
				t.Errorf("buttons %q, focus %d, default %t; want only Cancel, unfocused, no default",
					c.buttons, c.focus, c.hasDefault)
			}
		})
	}
}

// TestDialogEndReason checks the plain words and the detail of the
// ended dialog for each way a session ends, including a failed
// reconnect that wraps the refusal of its last attempt.
func TestDialogEndReason(t *testing.T) {
	refused := fmt.Errorf("%w: credssp: STATUS_LOGON_FAILURE", rdp.ErrAuthFailed)
	for _, tc := range []struct {
		cause  error
		reason string
	}{
		{nil, "The session ended."},
		{display.ErrReconnectCanceled, "You stopped reconnecting to the remote computer."},
		{fmt.Errorf("%w after 3 attempts: %w", rdp.ErrReconnectFailed, refused),
			"The connection to the remote computer was lost and could not be restored."},
		{refused, "The remote computer refused the sign-in."},
		{fmt.Errorf("%w: server certificate rejected", rdp.ErrTLSFailed),
			"The secure connection to the remote computer failed."},
		{fmt.Errorf("%w: %w", rdp.ErrMCSConnectFailed, rdp.ErrSecurityRequestChanged),
			"The security settings were changed on the way to the remote computer."},
		{rdp.ErrHeartbeatTimeout, "The remote computer stopped responding."},
		{fmt.Errorf("%w: other.example", rdp.ErrServerRedirect),
			"The remote computer redirected the session to another server."},
		{errTestLogoff, "The remote computer ended the session."},
		{&rdp.MCSDisconnectError{Reason: 3}, "The remote computer ended the session."},
		{io.ErrUnexpectedEOF, "The connection to the remote computer ended."},
	} {
		t.Run(fmt.Sprint(tc.cause), func(t *testing.T) {
			var d sessionDialog
			d.ended(tc.cause, time.Now())
			c, shown := d.content(time.Now())
			if !shown || c.title != "Disconnected" || !slices.Equal(c.body, []string{tc.reason}) {
				t.Fatalf("shown %t, dialog says %q %q; want %q", shown, c.title, c.body, tc.reason)
			}
			wantDetail := ""
			if tc.cause != nil && !errors.Is(tc.cause, display.ErrReconnectCanceled) {
				wantDetail = display.Sentence(tc.cause.Error())
			}
			if c.detail != wantDetail {
				t.Errorf("detail %q, want %q", c.detail, wantDetail)
			}
			if !slices.Equal(c.buttons, []string{"OK"}) || c.focus != 0 || !c.hasDefault {
				t.Errorf("buttons %q, focus %d, default %t; want OK focused as the default",
					c.buttons, c.focus, c.hasDefault)
			}
		})
	}
}

// TestDialogKeys checks that keys typed for the session cannot cancel a
// reconnect, that Tab reaches Cancel, and that the ended dialog ignores
// keys during its grace and then closes on Enter or Escape.
func TestDialogKeys(t *testing.T) {
	now := time.Now()
	var d sessionDialog
	d.reconnecting(now)
	d.attempted(rdp.ReconnectAttempt{Number: 1, Delay: time.Second}, now)
	for _, k := range []formKey{keyEnter, keyEscape, keyLeft} {
		if a := d.press(k, now); a != dialogActionNone {
			t.Errorf("key %d on the reconnecting dialog gave action %d", k, a)
		}
	}
	d.press(keyBackTab, now)
	d.press(keyTab, now)
	if a := d.press(keyEnter, now); a != dialogActionCancel {
		t.Errorf("Enter on the focused Cancel gave action %d", a)
	}

	d.ended(errTestLogoff, now)
	if a := d.press(keyEnter, now.Add(dialogKeyGrace-time.Millisecond)); a != dialogActionNone {
		t.Errorf("Enter during the key grace gave action %d", a)
	}
	later := now.Add(dialogKeyGrace)
	d.press(keyTab, later)
	if c, _ := d.content(later); c.focus != 0 {
		t.Errorf("Tab moved the focus to button %d of one", c.focus)
	}
	for _, k := range []formKey{keyEnter, keyEscape} {
		if a := d.press(k, later); a != dialogActionClose {
			t.Errorf("key %d on the ended dialog gave action %d", k, a)
		}
	}
}

// TestDialogMouse checks that a button acts only when the press and the
// release are both on it, and not when the dialog changed in between.
func TestDialogMouse(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		down, up int // -1 for away from the buttons
		end      bool
		want     dialogAction
	}{
		{name: "click", down: 0, up: 0, want: dialogActionCancel},
		{name: "released away", down: 0, up: -1},
		{name: "pressed away", down: -1, up: 0},
		{name: "dialog changed", down: 0, up: 0, end: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d sessionDialog
			d.attempted(rdp.ReconnectAttempt{Number: 1}, now)
			d.mouseDown(max(tc.down, 0), tc.down >= 0)
			if c, _ := d.content(now); tc.down >= 0 && c.pressed != tc.down {
				t.Errorf("pressed button %d, want %d", c.pressed, tc.down)
			}
			if tc.end {
				d.ended(errTestLogoff, now)
			}
			if a := d.mouseUp(max(tc.up, 0), tc.up >= 0); a != tc.want {
				t.Errorf("action %d, want %d", a, tc.want)
			}
		})
	}
}

// TestDialogStateOrder checks that the first end of a session stays: a
// later reconnect, attempt or end changes nothing, and a reconnect
// that completes after the user cancelled leaves the window on the
// ended dialog.
func TestDialogStateOrder(t *testing.T) {
	now := time.Now()
	var d sessionDialog
	if d.active() {
		t.Fatal("a new window shows a dialog")
	}
	d.attempted(rdp.ReconnectAttempt{Number: 1}, now)
	if kind, _ := d.state(); kind != dialogReconnecting {
		t.Fatalf("an attempt left dialog %d, want the reconnecting dialog", kind)
	}
	if !d.reconnected() || d.active() {
		t.Fatal("a reconnect did not show the session again")
	}
	d.reconnecting(now)
	d.ended(display.ErrReconnectCanceled, now)
	d.ended(errTestLogoff, now)
	d.reconnecting(now)
	d.attempted(rdp.ReconnectAttempt{Number: 2}, now)
	if d.reconnected() {
		t.Error("a reconnect after the end showed the session again")
	}
	if kind, cause := d.state(); kind != dialogEnded || !errors.Is(cause, display.ErrReconnectCanceled) {
		t.Errorf("dialog %d with cause %v, want the ended dialog with the first cause", kind, cause)
	}
}

// TestDialogLayout lays the ended dialog out with a long detail at two
// scales and in a window narrower than the dialog, and checks that its
// text and button stay inside the panel and the panel inside the
// window, and that the button's outline marks it as focused.
func TestDialogLayout(t *testing.T) {
	cause := fmt.Errorf("%w after 5 attempts: dial tcp 192.0.2.10:3389: connect: connection refused",
		rdp.ErrReconnectFailed)
	for _, tc := range []struct {
		size  image.Point
		scale float64
	}{
		{image.Pt(640, 400), 1},
		{image.Pt(1280, 800), 2},
		{image.Pt(300, 400), 1},
	} {
		t.Run(fmt.Sprint(tc.size, tc.scale), func(t *testing.T) {
			var d sessionDialog
			d.ended(cause, time.Now())
			c, _ := d.content(time.Now())
			faces, err := newFormFaces(tc.scale)
			if err != nil {
				t.Fatal(err)
			}
			l := layoutDialog(&c, faces, tc.size, tc.scale)
			if !l.panel.In(image.Rectangle{Max: tc.size}) {
				t.Fatalf("panel %v leaves the %v window", l.panel, tc.size)
			}
			inner := image.Rectangle{Max: l.panel.Size()}.Inset(l.px(20) - 1)
			for _, line := range l.lines {
				w := font.MeasureString(line.face, line.text).Round()
				if line.at.X+w > inner.Max.X || line.at.Y > inner.Max.Y {
					t.Errorf("line %q at %v, %d wide, leaves %v", line.text, line.at, w, inner)
				}
			}
			if len(l.buttons) != 1 || !l.buttons[0].In(inner) {
				t.Fatalf("buttons %v, want one inside %v", l.buttons, inner)
			}
			if i, ok := l.hit(l.panel.Min.Add(l.buttons[0].Min)); !ok || i != 0 {
				t.Errorf("hit on the button's corner gave %d, %t", i, ok)
			}
			if _, ok := l.hit(l.panel.Min); ok {
				t.Error("the panel's corner hit a button")
			}
			canvas := image.NewRGBA(image.Rectangle{Max: l.panel.Size()})
			renderDialog(canvas, &c, &l, faces.text)
			checkDialogPixels(t, canvas, l.buttons[0], l.px(2))
		})
	}
}

// checkDialogPixels checks the panel's background beside its left mark
// and the focused button's outline, width pixels wide.
func checkDialogPixels(t *testing.T, canvas *image.RGBA, button image.Rectangle, width int) {
	t.Helper()
	for _, want := range []struct {
		at image.Point
		c  color.RGBA
	}{
		{image.Pt(1, canvas.Bounds().Dy()/2), formError},
		{image.Pt(canvas.Bounds().Dx()/2, 2), formPanel},
		{button.Min, formAccent},
		{button.Min.Add(image.Pt(width-1, width-1)), formAccent},
		{button.Min.Add(image.Pt(width, width)), formPanel},
	} {
		if got := canvas.RGBAAt(want.at.X, want.at.Y); got != want.c {
			t.Errorf("pixel %v is %v, want %v", want.at, got, want.c)
		}
	}
}

// TestDialogCancelStopsReconnect drops a session that the client
// reconnects, holding the first attempt's notification until the window
// has its dialog. Cancel, focused with Tab, closes the client before
// the attempt waits, so that no attempt dials and the window shows the
// ended dialog with the cancel as the cause. Without Cancel the attempt
// dials, which shows the check would see a dial.
func TestDialogCancelStopsReconnect(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancel %t", cancel), func(t *testing.T) {
			server := rdptest.Listen(t)
			opts := &rdp.Options{Host: "127.0.0.1", Port: server.Port(), Username: "test",
				Width: windowW, Height: windowH, NoDPR: true, AutoReconnect: true, MaxReconnectAttempts: 3}
			c, err := rdp.NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			attempted, proceed := make(chan rdp.ReconnectAttempt, 1), make(chan struct{})
			c.OnReconnectAttempt(func(a rdp.ReconnectAttempt) {
				attempted <- a
				select {
				case <-proceed:
				case <-time.After(msgTimeout):
				}
			})
			if err := c.Connect(); err != nil {
				t.Fatal(err)
			}
			peer := server.Next(t, msgTimeout)
			g := newGame(c, opts, windowW, windowH)
			if err := peer.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-attempted:
			case <-time.After(msgTimeout):
				t.Fatal("the client made no reconnect attempt")
			}
			if content, shown := g.dialog.content(time.Now()); !shown || content.title != "Reconnecting" {
				t.Fatalf("shown %t, title %q, want the reconnecting dialog", shown, content.title)
			}
			if cancel {
				cancelWithKeys(t, g)
			}
			close(proceed)
			if !cancel {
				server.Next(t, msgTimeout)
				return
			}
			if !server.Quiet(3 * time.Second) {
				t.Error("a reconnect attempt dialed after Cancel")
			}
		})
	}
}

// cancelWithKeys presses Enter and Escape on the reconnecting dialog,
// which must do nothing, then Tab and Enter, which must cancel the
// reconnect, close the client and show the ended dialog.
func cancelWithKeys(t *testing.T, g *game) {
	t.Helper()
	now := time.Now()
	for _, k := range []formKey{keyEnter, keyEscape} {
		if a := g.dialog.press(k, now); a != dialogActionNone {
			t.Fatalf("key %d on the reconnecting dialog gave action %d", k, a)
		}
	}
	g.dialog.press(keyTab, now)
	if err := g.apply(g.dialog.press(keyEnter, now)); err != nil {
		t.Fatalf("Cancel returned %v", err)
	}
	if kind, cause := g.dialog.state(); kind != dialogEnded || !errors.Is(cause, display.ErrReconnectCanceled) {
		t.Fatalf("dialog %d with cause %v after Cancel, want the ended dialog with the cancel", kind, cause)
	}
	select {
	case <-g.client.SessionDone():
	case <-time.After(msgTimeout):
		t.Fatal("Cancel did not close the client")
	}
}

// TestFitScale checks the session pixels to a logical window pixel: one
// for a window of the session's size, two for a session at twice the
// window's size, and the larger ratio when the window's shape differs,
// as the screen is scaled to fit inside it.
func TestFitScale(t *testing.T) {
	for _, tc := range []struct {
		width, height    int
		windowW, windowH float64
		want             float64
	}{
		{640, 400, 640, 400, 1},
		{1280, 800, 640, 400, 2},
		{1280, 800, 640, 800, 2},
		{1280, 800, 1280, 400, 2},
	} {
		if got := fitScale(tc.width, tc.height, tc.windowW, tc.windowH); got != tc.want {
			t.Errorf("fitScale(%d, %d, %g, %g) = %g, want %g",
				tc.width, tc.height, tc.windowW, tc.windowH, got, tc.want)
		}
	}
}
