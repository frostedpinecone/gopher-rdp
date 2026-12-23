//go:build gui

package gui

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/rdpsnd"
)

// TestDialogRetry checks which ends offer Retry, that OK stays the default
// button at the right, and that keys reach Retry only through Tab.
func TestDialogRetry(t *testing.T) {
	now := time.Now()
	later := now.Add(dialogKeyGrace)
	refused := fmt.Errorf("%w: %w", rdp.ErrAuthFailed, nla.ErrCredentialsFatal)
	for _, tt := range []struct {
		name  string
		show  func(d *sessionDialog)
		title string
		want  []string
	}{
		{"lost", func(d *sessionDialog) { d.ended(io.ErrUnexpectedEOF, now) }, "Disconnected", []string{"Retry", "OK"}},
		{"canceled", func(d *sessionDialog) { d.ended(display.ErrReconnectCanceled, now) }, "Disconnected", []string{"Retry", "OK"}},
		{"logoff", func(d *sessionDialog) { d.ended(errTestLogoff, now) }, "Disconnected", []string{"OK"}},
		{"refused sign-in", func(d *sessionDialog) { d.connectFailed(refused, true, now) }, "Could not connect", []string{"OK"}},
		{"failed retry", func(d *sessionDialog) { d.connectFailed(io.EOF, true, now) }, "Could not connect", []string{"Retry", "OK"}},
		{"canceled retry", func(d *sessionDialog) { d.connectFailed(display.ErrReconnectCanceled, true, now) }, "Disconnected", []string{"Retry", "OK"}},
		{"invalid options", func(d *sessionDialog) { d.connectFailed(io.EOF, false, now) }, "Could not connect", []string{"OK"}},
	} {
		for _, order := range []string{"allowed before the end", "allowed after the end"} {
			var d sessionDialog
			if order == "allowed before the end" {
				d.allowRetry()
			}
			tt.show(&d)
			if order != "allowed before the end" {
				d.allowRetry()
			}
			c, _ := d.content(later)
			if c.title != tt.title || !slices.Equal(c.buttons, tt.want) || c.focus != len(tt.want)-1 || !c.hasDefault {
				t.Errorf("%s, %s: title %q, buttons %q with %d focused, want %q, %q with the last one", tt.name, order, c.title, c.buttons, c.focus, tt.title, tt.want)
			}
			if a := d.press(keyEnter, later); a != dialogActionClose {
				t.Errorf("%s: Enter gave action %d, want close", tt.name, a)
			}
			want := dialogActionClose
			if len(tt.want) > 1 {
				want = dialogActionRetry
			}
			d.press(keyTab, later)
			if a := d.press(keyEnter, later); a != want {
				t.Errorf("%s: Tab and Enter gave action %d, want %d", tt.name, a, want)
			}
		}
	}
	var d sessionDialog
	d.ended(io.ErrUnexpectedEOF, now)
	if c, _ := d.content(later); !slices.Equal(c.buttons, []string{"OK"}) {
		t.Errorf("a viewer without AllowRetry has buttons %q", c.buttons)
	}
}

// TestDialogRetryOutline draws the dialog with Retry focused: it has the
// thick outline, and OK the default button's thin one.
func TestDialogRetryOutline(t *testing.T) {
	now := time.Now()
	var d sessionDialog
	d.allowRetry()
	d.ended(io.ErrUnexpectedEOF, now)
	faces, err := newFormFaces(1)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		focus string
		want  [2][2]color.RGBA // each button's outline at its edge and one pixel in
	}{
		{"OK", [2][2]color.RGBA{{formBorder, formPanel}, {formAccent, formAccent}}},
		{"Retry", [2][2]color.RGBA{{formAccent, formAccent}, {formAccent, formPanel}}},
	} {
		c, _ := d.content(now)
		l := layoutDialog(&c, faces, image.Pt(windowW, windowH), 1)
		canvas := image.NewRGBA(image.Rectangle{Max: l.panel.Size()})
		renderDialog(canvas, &c, &l, faces.text)
		for i, r := range l.buttons {
			y := r.Min.Y + r.Dy()/2
			if got := [2]color.RGBA{canvas.RGBAAt(r.Min.X, y), canvas.RGBAAt(r.Min.X+1, y)}; got != tt.want[i] {
				t.Errorf("%s focused: button %d outlined %v, want %v", tt.focus, i, got, tt.want[i])
			}
		}
		d.press(keyTab, now.Add(dialogKeyGrace))
	}
}

// TestDialogConnecting checks the dialog while Retry connects: typed keys
// do nothing, Tab reaches Cancel, and what the old client still reports
// changes nothing.
func TestDialogConnecting(t *testing.T) {
	now := time.Now()
	var d sessionDialog
	d.allowRetry()
	d.ended(io.ErrUnexpectedEOF, now)
	d.connecting()
	d.ended(errTestLogoff, now)
	d.reconnecting(now)
	d.attempted(rdp.ReconnectAttempt{Number: 1}, now)
	if d.reconnected() {
		t.Error("the old client's reconnect showed the session")
	}
	c, shown := d.content(now)
	if !shown || c.title != "Connecting" || !slices.Equal(c.buttons, []string{"Cancel"}) || c.focus != -1 || c.hasDefault {
		t.Errorf("dialog %+v, shown %t", c, shown)
	}
	for _, k := range []formKey{keyEnter, keyEscape} {
		if a := d.press(k, now); a != dialogActionNone {
			t.Errorf("key %d gave action %d", k, a)
		}
	}
	d.press(keyTab, now)
	if a := d.press(keyEnter, now); a != dialogActionCancel {
		t.Errorf("Enter on the focused Cancel gave action %d", a)
	}
}

// retryLog records what a viewer reports to its options.
type retryLog struct {
	clients  []*rdp.Client
	failures []error
}

// options allows Retry and records.
func (l *retryLog) options() retryOptions {
	return newRetryOptions([]Option{
		AllowRetry(func(c *rdp.Client) { l.clients = append(l.clients, c) }),
		OnConnectFailure(func(err error) { l.failures = append(l.failures, err) }),
	})
}

// lostSession returns the window of a session whose connection to srv
// through the returned proxy was lost, in a window of 500×400.
func lostSession(t *testing.T, srv *rdptest.Server, log *retryLog) (*sessionWindow, *rdptest.Proxy) {
	t.Helper()
	proxy := rdptest.NewProxy(t, srv)
	opts := &rdp.Options{Host: "127.0.0.1", Port: proxy.Port(), Username: "test", Width: windowW, Height: windowH, NoDPR: true}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	peer := srv.Next(t, msgTimeout)
	w := newSessionWindow(newGame(c, opts, windowW, windowH), opts, log.options())
	w.size = image.Pt(500, 400)
	if err := peer.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	expectRetryDialog(t, w, "Disconnected")
	return w, proxy
}

// expectRetryDialog waits for the ended dialog with the title and Retry.
func expectRetryDialog(t *testing.T, w *sessionWindow, title string) {
	t.Helper()
	deadline := time.Now().Add(msgTimeout)
	for {
		c, shown := w.dialog.content(time.Now())
		if shown && c.title == title && slices.Equal(c.buttons, []string{"Retry", "OK"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dialog %+v, shown %t, want %q with Retry", c, shown, title)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// nextResult waits for the result of a retry and hands it to the window.
func nextResult(t *testing.T, w *sessionWindow) {
	t.Helper()
	select {
	case r := <-w.results:
		w.receive(r)
	case <-time.After(msgTimeout):
		t.Fatal("the retry has no result")
	}
}

// TestSessionRetry loses a session. Retry fails while the server is away
// and then replaces the session in the same window, at the window's size,
// keeping what belongs to the window. The new session can be lost and
// retried too, and closing the window closes the client it created.
func TestSessionRetry(t *testing.T) {
	srv := rdptest.Listen(t)
	var log retryLog
	w, proxy := lostSession(t, srv, &log)
	first := w.game
	first.grab, first.view.scale = &keyboardGrab{}, 7

	proxy.Set(rdptest.ProxyRefuse)
	if err := w.apply(dialogActionRetry); err != nil {
		t.Fatal(err)
	}
	if kind, _ := w.dialog.state(); kind != dialogConnecting {
		t.Errorf("dialog %d while connecting, want %d", kind, dialogConnecting)
	}
	nextResult(t, w)
	expectRetryDialog(t, w, "Could not connect")
	if len(log.failures) != 1 || w.game != first {
		t.Errorf("failures %v, session replaced: %t; want one failure", log.failures, w.game != first)
	}

	proxy.Set(rdptest.ProxyForward)
	for range 2 {
		before := w.game
		if err := w.apply(dialogActionRetry); err != nil {
			t.Fatal(err)
		}
		peer := srv.Next(t, msgTimeout)
		nextResult(t, w)
		g := w.game
		if g == before || g.dialog.active() || g.window != w || g.client != log.clients[len(log.clients)-1] {
			t.Fatalf("the window shows the old session or a dialog")
		}
		if g.width != 500 || g.height != 400 || g.resizing.last != image.Pt(500, 400) {
			t.Errorf("session %dx%d in a window of %v, want 500x400", g.width, g.height, g.resizing.last)
		}
		if g.grab != first.grab || g.view.scale != 7 {
			t.Error("the window's keyboard grab or dialog view was lost")
		}
		if !before.sound.closed || g.sound.closed {
			t.Errorf("sound closed: old %t, new %t", before.sound.closed, g.sound.closed)
		}
		if err := peer.Raw.Close(); err != nil {
			t.Fatal(err)
		}
		expectRetryDialog(t, w, "Disconnected")
	}

	if err := w.apply(dialogActionRetry); err != nil {
		t.Fatal(err)
	}
	srv.Next(t, msgTimeout)
	nextResult(t, w)
	w.close()
	select {
	case <-w.client.SessionDone():
	default:
		t.Error("closing the window left the session running")
	}
	if len(log.clients) != 4 || len(log.failures) != 1 {
		t.Errorf("the caller saw %d clients and failures %v, want 4 and one", len(log.clients), log.failures)
	}
}

// TestSessionRetryCancel cancels a retry that gets no answer, with the
// dialog and with the disconnect shortcut, and closes the window during
// one. Its client closes. After Cancel the next Retry connects, and the
// canceled one's result changes nothing.
func TestSessionRetryCancel(t *testing.T) {
	for _, how := range []string{"cancel", "shortcut", "window"} {
		t.Run(how, func(t *testing.T) {
			srv := rdptest.Listen(t)
			var log retryLog
			w, proxy := lostSession(t, srv, &log)
			proxy.Set(rdptest.ProxyHold)
			if err := w.apply(dialogActionRetry); err != nil {
				t.Fatal(err)
			}
			<-proxy.Lost
			client := log.clients[0]
			switch how {
			case "cancel":
				if err := w.apply(dialogActionCancel); err != nil {
					t.Fatal(err)
				}
			case "shortcut":
				w.disconnect()
				if cause := client.DisconnectCause(); !errors.Is(cause, display.ErrDisconnectShortcut) {
					t.Errorf("the retry ended with %v, want the shortcut", cause)
				}
			default:
				w.close()
			}
			select {
			case <-client.SessionDone():
			case <-time.After(msgTimeout):
				t.Fatal("the client goes on connecting")
			}
			if how != "cancel" {
				if len(log.failures) != 0 {
					t.Errorf("reported %v, which is no failed connection", log.failures)
				}
				return
			}
			expectRetryDialog(t, w, "Disconnected")
			if len(log.failures) != 1 || !errors.Is(log.failures[0], display.ErrReconnectCanceled) {
				t.Errorf("reported %v, want the cancel", log.failures)
			}
			proxy.Set(rdptest.ProxyForward)
			if err := w.apply(dialogActionRetry); err != nil {
				t.Fatal(err)
			}
			nextResult(t, w)
			srv.Next(t, msgTimeout)
			if w.dialog.active() { // the first result was the canceled one's
				nextResult(t, w)
			}
			if w.dialog.active() || w.client != log.clients[1] || len(log.failures) != 1 {
				t.Errorf("the window does not show the session of the second retry, failures %v", log.failures)
			}
		})
	}
}

// TestSessionRetryInvalid retries with options that no client takes. The
// viewer says so and offers no further Retry.
func TestSessionRetryInvalid(t *testing.T) {
	var log retryLog
	w, _ := lostSession(t, rdptest.Listen(t), &log)
	w.opts.Host = ""
	if err := w.apply(dialogActionRetry); err != nil {
		t.Fatal(err)
	}
	c, _ := w.dialog.content(time.Now())
	if c.title != "Could not connect" || !slices.Equal(c.buttons, []string{"OK"}) || len(log.failures) != 1 {
		t.Errorf("dialog %+v and failures %v", c, log.failures)
	}
}

// TestSoundPlayer plays the sound of two sessions with different rates in
// one program, which can have only one audio context. No game loop runs,
// so no audio device opens. A pause drops what is left, and the next
// sample plays again; a closed player stays silent.
func TestSoundPlayer(t *testing.T) {
	sample := func(rate uint32) *rdpsnd.AudioSample {
		return &rdpsnd.AudioSample{Format: rdpsnd.AudioFormat{Channels: 2, SamplesPerSec: rate, BitsPerSample: 16}, Data: make([]byte, 400)}
	}
	for i, rate := range []uint32{48000, 44100, 0} {
		p := soundPlayer{log: slog.New(slog.DiscardHandler)}
		p.play(sample(rate))
		p.play(sample(rate))
		if p.player == nil || !p.player.IsPlaying() || p.stream.count != 800 {
			t.Fatalf("session %d: not playing 800 bytes", i)
		}
		old := p.player
		p.pause()
		p.pause()
		if old.IsPlaying() {
			t.Errorf("session %d: plays after the server closed the sound", i)
		}
		p.play(sample(rate))
		if p.player == nil || p.player == old || !p.player.IsPlaying() || p.stream.count != 400 {
			t.Errorf("session %d: the next sound does not play alone", i)
		}
		old = p.player
		p.close()
		p.play(sample(rate))
		if old.IsPlaying() || p.player != nil {
			t.Errorf("session %d: plays after the session", i)
		}
	}
}

// TestResampled checks that a second of sound at another rate lasts a
// second at the context's.
func TestResampled(t *testing.T) {
	stream := newPCMStream()
	loud := strings.Repeat("\x00\x40", 2*22050)
	stream.write([]byte(loud))
	out := make([]byte, 4*96000)
	if _, err := io.ReadFull(resampled(stream, 22050, 48000), out); err != nil {
		t.Fatal(err)
	}
	last := 0
	for i := 0; i < len(out); i += 4 {
		if out[i+1] >= 0x20 && out[i+1] < 0x80 {
			last = i / 4
		}
	}
	if last < 47900 || last > 48100 {
		t.Errorf("the sound ends after %d of 48000 frames", last)
	}
}
