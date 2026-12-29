//go:build gui

package gui

import (
	"image"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// TestFormStartupSize submits the form to a loopback server. A resize
// during the handoff must not replace the settings saved for Retry.
func TestFormStartupSize(t *testing.T) {
	srv := rdptest.ListenDesktop(t, 640, 480)
	base := &rdp.Options{Host: "127.0.0.1", Port: srv.Port(), Username: "fixture", NoDPR: true}
	l := &launcher{
		base: base, form: newConnectForm(base), size: image.Pt(320, 240),
		results: make(chan connectResult, 1),
		connect: func(opts *rdp.Options) (*rdp.Client, error) {
			client, err := rdp.NewClient(opts)
			if err != nil {
				return nil, err
			}
			return client, client.Connect()
		},
	}
	l.submit()
	if l.form.err != "" {
		t.Fatal(l.form.err)
	}
	resizeOnConnect(t, srv.Next(t, msgTimeout))
	select {
	case r := <-l.results:
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.client.Close()
		w := newSessionWindow(r.session, l.opts, l.retries)
		defer w.close()
		if w.opts.Width != 320 || w.opts.Height != 240 || !w.opts.NoDPR || w.opts.Port != srv.Port() {
			t.Errorf("saved settings %dx%d, NoDPR %t, port %d", w.opts.Width, w.opts.Height, w.opts.NoDPR, w.opts.Port)
		}
		checkStartupSize(t, w.game)
	case <-time.After(msgTimeout):
		t.Fatal("form handoff did not complete")
	}
}

// TestRetryStartupSize changes the desktop as soon as the replacement
// connects, before the window necessarily has its callbacks in place.
func TestRetryStartupSize(t *testing.T) {
	srv := rdptest.Listen(t)
	var log retryLog
	w, _ := lostSession(t, srv, &log)
	defer w.close()
	if err := w.apply(dialogActionRetry); err != nil {
		t.Fatal(err)
	}
	resizeOnConnect(t, srv.Next(t, msgTimeout))
	nextResult(t, w)
	if len(log.clients) != 1 || w.client != log.clients[0] || w.resizing.last != image.Pt(500, 400) {
		t.Fatal("Retry lost the new client or the requested window size")
	}
	checkStartupSize(t, w.game)
}

// resizeOnConnect changes the resolution right after Font Map.
func resizeOnConnect(t *testing.T, peer *rdptest.Session) {
	t.Helper()
	if err := peer.TLS.SetDeadline(time.Now().Add(msgTimeout)); err != nil {
		t.Fatal(err)
	}
	reactivateAt(t, peer, 800, 600)()
}

// checkStartupSize checks the size adopted by the window, including its
// backing image. The resize can land before or after viewer registration.
func checkStartupSize(t *testing.T, g *game) {
	t.Helper()
	var size, pixels image.Point
	for deadline := time.Now().Add(msgTimeout); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		g.mu.Lock()
		size, pixels = image.Pt(g.width, g.height), g.screen.Bounds().Size()
		g.mu.Unlock()
		if size == image.Pt(800, 600) && pixels == size {
			return
		}
	}
	t.Fatalf("viewer %v and screen %v, want (800,600)", size, pixels)
}
