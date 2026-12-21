//go:build gui

package gui

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/hajimehoshi/ebiten/v2"
)

// stateListener stands in for the CLI's callbacks: it counts the final
// notifications and reconnects, and can hold a recovery at its
// reconnecting callback until released.
type stateListener struct {
	ended       atomic.Int32
	reconnected atomic.Int32
	lost        chan struct{} // closed when the connection is lost
	release     chan struct{} // closing it lets the recovery go on
	final       chan error    // each final notification's error
}

// newStateListener registers the listener's callbacks on c, as the CLI
// does before connecting.
func newStateListener(c *rdp.Client) *stateListener {
	l := &stateListener{lost: make(chan struct{}), release: make(chan struct{}), final: make(chan error, 4)}
	c.OnDisconnect(func(err error) {
		l.ended.Add(1)
		l.final <- err
	})
	c.OnReconnecting(func() {
		close(l.lost)
		select {
		case <-l.release:
		case <-time.After(msgTimeout):
		}
	})
	c.OnReconnected(func() { l.reconnected.Add(1) })
	return l
}

// stateEnding is how a TestSessionEndBeforeAttach case ends the
// connection, and the window state it must lead to.
type stateEnding struct {
	name      string
	logoff    bool // the server logs the session off rather than dropping it
	reconnect bool // the client recovers, held until the test releases it
}

// end ends the connection as e says and waits until the listener has
// heard of it: the final notification, or the start of the recovery.
func (e stateEnding) end(t *testing.T, peer *rdptest.Session, l *stateListener) {
	t.Helper()
	if e.logoff {
		if _, err := peer.TLS.Write(rdptest.DataTPDU([]byte{0x21, 0x80})); err != nil {
			t.Fatal(err)
		}
	} else if err := peer.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	if e.reconnect {
		select {
		case <-l.lost:
		case <-time.After(msgTimeout):
			t.Fatal("the client did not start to reconnect")
		}
		return
	}
	select {
	case err := <-l.final:
		if errors.Is(err, rdp.ErrDisconnected) != e.logoff {
			t.Fatalf("the final notification gave %v", err)
		}
	case <-time.After(msgTimeout):
		t.Fatal("no final notification")
	}
}

// stateConnect connects a client with the listener registered to a new
// loopback server, with options taken from base.
func stateConnect(t *testing.T, base *rdp.Options, e stateEnding) (*rdp.Client, *rdptest.Session, *stateListener) {
	t.Helper()
	server := rdptest.Listen(t)
	opts := *base
	if opts.Host == "" {
		opts.Host, opts.Port, opts.Username = "127.0.0.1", server.Port(), "test"
	}
	opts.Width, opts.Height, opts.NoDPR = windowW, windowH, true
	opts.AutoReconnect, opts.MaxReconnectAttempts = e.reconnect, 1
	c, err := rdp.NewClient(&opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	l := newStateListener(c)
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	return c, server.Next(t, msgTimeout), l
}

// attachThroughForm submits the connection form with a connect function
// that waits, once connected, while the test ends the connection as e
// says, and returns the window the form made with its listener.
func attachThroughForm(t *testing.T, e stateEnding) (*game, *stateListener) {
	t.Helper()
	server := rdptest.Listen(t)
	base := &rdp.Options{Host: "127.0.0.1", Port: server.Port(), Username: "test", NoDPR: true}
	type attempt struct {
		client   *rdp.Client
		listener *stateListener
	}
	connected, proceed := make(chan attempt, 1), make(chan struct{})
	connect := func(opts *rdp.Options) (*rdp.Client, error) {
		opts.AutoReconnect, opts.MaxReconnectAttempts = e.reconnect, 1
		c, err := rdp.NewClient(opts)
		if err != nil {
			return nil, err
		}
		l := newStateListener(c)
		if err := c.Connect(); err != nil {
			return nil, err
		}
		connected <- attempt{c, l}
		select {
		case <-proceed:
		case <-time.After(2 * msgTimeout):
		}
		return c, nil
	}
	f := &launcher{base: base, form: newConnectForm(base), connect: connect, results: make(chan connectResult, 1)}
	f.submit()
	var a attempt
	select {
	case a = <-connected:
	case r := <-f.results:
		t.Fatalf("the form's connection attempt failed: %v", r.err)
	case <-time.After(msgTimeout):
		t.Fatal("the form's connection attempt did not connect")
	}
	t.Cleanup(func() { _ = a.client.Close() })
	e.end(t, server.Next(t, msgTimeout), a.listener)
	close(proceed)
	select {
	case r := <-f.results:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.session, a.listener
	case <-time.After(msgTimeout):
		t.Fatal("the form did not attach the window")
		return nil, nil
	}
}

// TestSessionEndBeforeAttach ends a session's connection by logoff, by
// a drop, and by a drop the client recovers from, with the window
// attached before, after the listener heard of it, or through the
// connection form's handoff. Every order leaves the window in the same
// state, showing a dialog, so that it cannot take the keyboard: after a
// logoff or a drop the dialog about the ended session with its cause,
// which stays open until its OK closes the window, and during a
// recovery the reconnecting dialog, which the recovery closes. The
// CLI's listener hears of the end once.
func TestSessionEndBeforeAttach(t *testing.T) {
	endings := []stateEnding{
		{name: "logoff", logoff: true},
		{name: "drop"},
		{name: "recovery", reconnect: true},
	}
	for _, e := range endings {
		for _, attach := range []string{"before", "after", "form"} {
			t.Run(e.name+"/"+attach, func(t *testing.T) {
				var g *game
				var l *stateListener
				switch attach {
				case "form":
					g, l = attachThroughForm(t, e)
				default:
					opts := &rdp.Options{}
					var c *rdp.Client
					var peer *rdptest.Session
					c, peer, l = stateConnect(t, opts, e)
					if attach == "before" {
						g = newGame(c, opts, windowW, windowH)
					}
					e.end(t, peer, l)
					if attach == "after" {
						g = newGame(c, opts, windowW, windowH)
					}
				}
				checkEndDialog(t, g, e)
				if e.reconnect {
					close(l.release)
					checkRecovered(t, g, l)
				}
				ends := int32(1)
				if e.reconnect {
					ends = 0
				}
				if n := l.ended.Load(); n != ends {
					t.Errorf("the listener heard of the end %d times, want %d", n, ends)
				}
			})
		}
	}
}

// checkEndDialog checks the dialog a window shows after the connection
// ended as e says: the reconnecting dialog during a recovery, and
// otherwise the ended dialog with the cause, whose OK alone, after its
// key grace, closes the window.
func checkEndDialog(t *testing.T, g *game, e stateEnding) {
	t.Helper()
	kind, cause := g.dialog.state()
	if e.reconnect {
		if kind != dialogReconnecting {
			t.Errorf("dialog %d during a recovery, want the reconnecting dialog", kind)
		}
		return
	}
	if kind != dialogEnded || cause == nil || errors.Is(cause, rdp.ErrDisconnected) != e.logoff {
		t.Fatalf("dialog %d with cause %v, want the ended dialog with the %s's cause", kind, cause, e.name)
	}
	if err := g.apply(dialogActionNone); err != nil {
		t.Errorf("the ended dialog with no action returned %v", err)
	}
	later := time.Now().Add(dialogKeyGrace)
	if err := g.apply(g.dialog.press(keyEnter, later)); !errors.Is(err, ebiten.Termination) {
		t.Errorf("Enter on the ended dialog returned %v, want ebiten.Termination", err)
	}
}

// checkRecovered waits for the listener to hear of the reconnect, which
// the window's own callback hears of first, and checks the window is
// connected again and the listener heard of it once.
func checkRecovered(t *testing.T, g *game, l *stateListener) {
	t.Helper()
	for deadline := time.Now().Add(msgTimeout); l.reconnected.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the client did not reconnect")
		}
	}
	if g.dialog.active() {
		t.Error("the window kept its dialog after the recovery")
	}
	if n := l.reconnected.Load(); n != 1 {
		t.Errorf("the listener heard of the reconnect %d times", n)
	}
}

// TestSessionPointerAttachAndReconnect hides the session's pointer with
// the window attached before or after: either way the window hides it. A
// reconnect that brings no pointer update then gives the window the
// default pointer back.
func TestSessionPointerAttachAndReconnect(t *testing.T) {
	for _, attach := range []string{"before", "after"} {
		t.Run("attached "+attach, func(t *testing.T) {
			server := rdptest.Listen(t)
			opts := &rdp.Options{Host: "127.0.0.1", Port: server.Port(), Username: "test",
				Width: windowW, Height: windowH, NoDPR: true, AutoReconnect: true, MaxReconnectAttempts: 1}
			c, err := rdp.NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			if err := c.Connect(); err != nil {
				t.Fatal(err)
			}
			peer := server.Next(t, msgTimeout)
			var g *game
			hidden := make(chan struct{})
			if attach == "before" {
				g = newGame(c, opts, windowW, windowH)
			} else {
				c.OnPointer(func(u *rdp.PointerUpdate) {
					if u.Type == rdp.PointerNull {
						close(hidden)
					}
				})
			}
			if _, err := peer.TLS.Write(rdptest.ShareData(pdu.PDUType2Pointer, 0, le16(1, 0, 0, 0))); err != nil {
				t.Fatal(err)
			}
			if attach == "after" {
				select {
				case <-hidden:
				case <-time.After(msgTimeout):
					t.Fatal("the hidden pointer never arrived")
				}
				g = newGame(c, opts, windowW, windowH)
			}
			for deadline := time.Now().Add(msgTimeout); !cursorHidden(g); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the window never hid the pointer the session hid")
				}
			}
			awaitReconnect(t, c, c.GetOnReconnected(), peer.Raw.Close)
			if cursorHidden(g) {
				t.Error("after a reconnect with no pointer update the window still hides the pointer")
			}
		})
	}
}

// cursorHidden reports whether the window hides the pointer.
func cursorHidden(g *game) bool {
	g.cursorMu.Lock()
	defer g.cursorMu.Unlock()
	return g.cursor.hidden
}
