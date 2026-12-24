//go:build gui

package gui

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// The reasons that the dialogs in these tests give.
const (
	reasonLost       = "The connection to the remote computer ended."
	reasonNoSession  = "The session could not be opened."
	reasonNoRetry    = "You stopped connecting to the remote computer."
	reasonNoRestore  = "You stopped reconnecting to the remote computer."
	reasonServerEnds = "The remote computer ended the session."
)

// nextDialog waits for the next dialog state that the broker has for a
// child.
func nextDialog(t *testing.T, s *brokerState, child int) dialogState {
	t.Helper()
	var msg []byte
	for timeout := time.After(msgTimeout); msg == nil; {
		select {
		case <-s.children[child].dialog.wake:
			msg = s.children[child].dialog.take() // nil if the last one was newer
		case <-timeout:
			t.Fatalf("child %d got no dialog", child)
		}
	}
	kind, payload, err := ReadMsg(bytes.NewReader(msg), nil)
	if err != nil || kind != MsgDialog {
		t.Fatalf("child %d got message %d, %v, want a dialog", child, kind, err)
	}
	var state dialogState
	if err := json.Unmarshal(payload, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// expectDialogs waits until both children have a dialog of the kind that
// says reason, and checks that only the first one shows it. It returns the
// first one's.
func expectDialogs(t *testing.T, s *brokerState, kind dialogKind, reason string, retry bool) dialogState {
	t.Helper()
	var first dialogState
	for i := range s.children {
		for {
			state := nextDialog(t, s, i)
			if state.Here != (i == 0) {
				t.Errorf("child %d shows the dialog: %t", i, state.Here)
			}
			if state.Kind == kind && state.Ending.Reason == reason {
				if state.Ending.Retry != retry {
					t.Errorf("child %d is offered Retry: %t, want %t", i, state.Ending.Retry, retry)
				}
				if i == 0 {
					first = state
				}
				break
			}
		}
	}
	return first
}

// lostBroker returns a broker with Retry whose session was lost behind the
// returned proxy.
func lostBroker(t *testing.T, srv *rdptest.Server, log *retryLog) (*brokerState, *rdptest.Proxy) {
	t.Helper()
	proxy := rdptest.NewProxy(t, srv)
	s := portBroker(t, proxy.Port(), 0, log.options())
	if err := srv.Next(t, msgTimeout).Raw.Close(); err != nil {
		t.Fatal(err)
	}
	expectDialogs(t, s, dialogEnded, reasonLost, true)
	return s, proxy
}

// expectClosing waits until the broker closes its windows.
func expectClosing(t *testing.T, s *brokerState) {
	t.Helper()
	select {
	case <-s.quit:
	case <-time.After(msgTimeout):
		t.Fatal("the windows stay open")
	}
}

// TestBrokerReconnectDialog drops a connection that the client restores.
// Both windows hear of the reconnect, its attempts and the recovery.
// Cancel then changes nothing; during another reconnect it ends the
// session, whose dialog has no Retry without AllowRetry.
func TestBrokerReconnectDialog(t *testing.T) {
	srv := rdptest.Listen(t)
	proxy := rdptest.NewProxy(t, srv)
	s := portBroker(t, proxy.Port(), 3, newRetryOptions(nil))
	proxy.Set(rdptest.ProxyRefuse)
	if err := srv.Next(t, msgTimeout).Raw.Close(); err != nil {
		t.Fatal(err)
	}
	var second dialogState
	for second.Attempt < 2 {
		second = nextDialog(t, s, 0)
		if second.Kind != dialogReconnecting || !second.Here {
			t.Fatalf("dialog %+v, want the reconnect in the primary window", second)
		}
	}
	// The proxy closes without reading, which can reach the client as a reset.
	refused := strings.Contains(second.Error, "EOF") || strings.Contains(second.Error, "connection reset")
	if second.Limit != 3 || second.DelayMS < 500 || second.DelayMS > 2000 || !refused {
		t.Errorf("second attempt %+v, want 2 of 3 in up to 2 s after a refused one", second)
	}
	if other := nextDialog(t, s, 1); other.Kind != dialogReconnecting || other.Here {
		t.Errorf("the other window has dialog %+v, want the reconnect without its dialog", other)
	}
	proxy.Set(rdptest.ProxyForward)
	peer := srv.Next(t, 2*msgTimeout)
	expectDialogs(t, s, dialogNone, "", false)
	expectFrames(t, s, peer, 320)

	s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionCancel)})
	expectFrames(t, s, peer, 320)

	for len(proxy.Lost) > 0 {
		<-proxy.Lost // the refused attempts
	}
	proxy.Set(rdptest.ProxyHold)
	if err := peer.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	<-proxy.Lost
	s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionCancel)})
	if e := expectDialogs(t, s, dialogEnded, reasonNoRestore, false).Ending; !e.ByUser {
		t.Errorf("ending %+v, want the user's", e)
	}
	s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionRetry)})
	if s.dialog.Kind != dialogEnded {
		t.Error("the broker retries without AllowRetry")
	}
	s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionClose)})
	expectClosing(t, s)
}

// TestBrokerRetry loses a session for good. A window is resized meanwhile.
// Retry fails while the server is away, and then starts one session with
// the new layout although both windows ask for it. Its frames reach both
// windows, local clipboard text goes out again, and a logoff leaves only
// OK.
func TestBrokerRetry(t *testing.T) {
	srv := rdptest.Listen(t)
	var log retryLog
	s, proxy := lostBroker(t, srv, &log)
	s.clipMu.Lock()
	s.hasClipText, s.lastClipText = true, "shared"
	s.clipMu.Unlock()
	s.handleChildMessage(1, MsgChildResize, le16(400, 240))

	retry := func() {
		var asked sync.WaitGroup
		for i := range s.children {
			asked.Go(func() { s.handleChildMessage(i, MsgChildDialog, []byte{byte(dialogActionRetry)}) })
		}
		asked.Wait()
	}
	proxy.Set(rdptest.ProxyRefuse)
	retry()
	// The proxy closes the connection, which the client sees as its end or,
	// if it was still sending, as a reset.
	if e := expectDialogs(t, s, dialogEnded, reasonNoSession, true).Ending; e.Title != "Could not connect" ||
		!strings.Contains(e.Detail, "EOF") && !strings.Contains(e.Detail, "connection reset") {
		t.Errorf("ending %+v", e)
	}
	proxy.Set(rdptest.ProxyForward)
	retry()
	peer := srv.Next(t, msgTimeout)
	expectWidths(t, s, peer, 320, 400)
	if state := expectDialogs(t, s, dialogNone, "", false); state.Session != 1 {
		t.Errorf("session %d, want 1", state.Session)
	}
	childGets(t, s, 0, MsgResendLocks)
	expectFrames(t, s, peer, 320)
	if !srv.Quiet(300 * time.Millisecond) {
		t.Error("the windows started two sessions")
	}
	if len(log.clients) != 2 || len(log.failures) != 1 || s.current() != log.clients[1] {
		t.Errorf("the caller saw %d clients and failures %v, want 2 and one", len(log.clients), log.failures)
	}
	if s.hasClipText {
		t.Error("the broker takes the old session's clipboard text for the new one's")
	}
	s.handleChildMessage(0, MsgChildResize, le16(360, 240))
	peer = srv.Next(t, msgTimeout)
	expectWidths(t, s, peer, 360, 400)

	expectDialogs(t, s, dialogNone, "", false)
	if _, err := peer.TLS.Write(rdptest.ShareData(0x2F, 0, le16(0x0C, 0))); err != nil {
		t.Fatal(err)
	}
	if err := peer.Raw.Close(); err != nil {
		t.Fatal(err)
	}
	expectDialogs(t, s, dialogEnded, reasonServerEnds, false)
}

// TestBrokerRetryCancel stops a retry that gets no answer: with Cancel,
// after which Retry works, with the disconnect shortcut and by closing the
// windows. Only Cancel counts as a failed connection.
func TestBrokerRetryCancel(t *testing.T) {
	for _, how := range []string{"cancel", "shortcut", "close"} {
		t.Run(how, func(t *testing.T) {
			srv := rdptest.Listen(t)
			var log retryLog
			s, proxy := lostBroker(t, srv, &log)
			proxy.Set(rdptest.ProxyHold)
			s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionRetry)})
			<-proxy.Lost
			expectDialogs(t, s, dialogConnecting, "", false)
			switch how {
			case "cancel":
				s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionCancel)})
				expectDialogs(t, s, dialogEnded, reasonNoRetry, true)
			case "shortcut":
				if s.handleChildMessage(1, MsgChildDisconnect, nil) {
					t.Error("the broker goes on reading a window that closes")
				}
				expectClosing(t, s)
				if cause := log.clients[0].DisconnectCause(); !errors.Is(cause, display.ErrDisconnectShortcut) {
					t.Errorf("the retry ended with %v, want the shortcut", cause)
				}
			default:
				s.shutdown()
				if err := s.retries.close(); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-log.clients[0].SessionDone():
			case <-time.After(msgTimeout):
				t.Fatal("the client goes on connecting")
			}
			if how != "cancel" {
				time.Sleep(50 * time.Millisecond) // for a late report
				if len(log.failures) != 0 {
					t.Errorf("reported %v, which is no failed connection", log.failures)
				}
				return
			}
			if len(log.failures) != 1 || !errors.Is(log.failures[0], display.ErrReconnectCanceled) {
				t.Errorf("reported %v, want the cancel", log.failures)
			}
			proxy.Set(rdptest.ProxyForward)
			s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionRetry)})
			srv.Next(t, msgTimeout)
			expectDialogs(t, s, dialogNone, "", false)
		})
	}
}

// TestBrokerRetryInvalid retries with options that no client takes, which
// offers no further Retry.
func TestBrokerRetryInvalid(t *testing.T) {
	var log retryLog
	s, _ := lostBroker(t, rdptest.Listen(t), &log)
	s.mu.Lock()
	s.opts.Host = ""
	s.mu.Unlock()
	s.handleChildMessage(0, MsgChildDialog, []byte{byte(dialogActionRetry)})
	expectDialogs(t, s, dialogEnded, reasonNoSession, false)
	if len(log.failures) != 1 {
		t.Errorf("reported %v, want one failure", log.failures)
	}
}

// TestBrokerDialogMoves closes the primary window while it shows the
// dialog: the next window still open shows it. Without a dialog, or while
// all windows close, nothing is sent.
func TestBrokerDialogMoves(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	s := newBroker(c, &rdp.Options{}, []MonitorInfo{{}, {Primary: true}, {}}, slog.New(slog.DiscardHandler), newRetryOptions(nil))
	for i := range s.children {
		s.children[i] = &childProc{dialog: dialogMail{wake: make(chan struct{}, 1)}}
	}
	here := func() []bool {
		shown := make([]bool, len(s.children))
		for i := range shown {
			shown[i] = nextDialog(t, s, i).Here
		}
		return shown
	}
	s.childLeft(2)
	s.endDialog(display.SessionEnding(io.EOF))
	if got := here(); !slices.Equal(got, []bool{false, true, false}) {
		t.Errorf("the dialog is in %v, want the primary window", got)
	}
	s.childLeft(1)
	if got := here(); !slices.Equal(got, []bool{true, false, false}) {
		t.Errorf("after the primary window closed the dialog is in %v, want the first", got)
	}
	s.shutdown()
	s.childLeft(0)
	for i, child := range s.children {
		if child.dialog.take() != nil {
			t.Errorf("child %d got a dialog although all windows close", i)
		}
	}
}

// TestBrokerCloseWithoutCause closes the client as a program does that is
// done with it. The windows close without a dialog.
func TestBrokerCloseWithoutCause(t *testing.T) {
	srv := rdptest.Listen(t)
	s := loopbackBroker(t, srv)
	srv.Next(t, msgTimeout)
	if err := s.current().Close(); err != nil {
		t.Fatal(err)
	}
	expectClosing(t, s)
	if msg := s.children[0].dialog.take(); msg != nil {
		t.Errorf("the window got a dialog, %q", msg)
	}
}

// TestDialogMail checks that a slow writer gets the latest state, once.
func TestDialogMail(t *testing.T) {
	m := dialogMail{wake: make(chan struct{}, 1)}
	m.put([]byte("old"))
	m.put([]byte("new"))
	<-m.wake
	if got := m.take(); string(got) != "new" {
		t.Errorf("took %q, want the latest", got)
	}
	if got := m.take(); got != nil || len(m.wake) != 0 {
		t.Errorf("took %q again, %d wakes left", got, len(m.wake))
	}
}

// TestDialogApply applies the broker's states to a window's dialog. A
// further attempt keeps the focus on Cancel.
func TestDialogApply(t *testing.T) {
	now := time.Now()
	var d sessionDialog
	d.allowRetry()
	d.apply(dialogState{Kind: dialogReconnecting}, now)
	if _, shown := d.content(now); shown || !d.active() {
		t.Error("a reconnect without an attempt shows its dialog at once")
	}
	d.apply(dialogState{Kind: dialogReconnecting, Attempt: 1, Limit: 3, DelayMS: 2500, Error: "broken pipe"}, now)
	d.press(keyTab, now)
	d.apply(dialogState{Kind: dialogReconnecting, Attempt: 2, Limit: 3, DelayMS: 1500}, now)
	c, _ := d.content(now)
	if want := []string{"The connection to the remote computer was lost.", "Trying again in 2 seconds (attempt 2 of 3)."}; !slices.Equal(c.body, want) || c.detail != "" || c.focus != 0 {
		t.Errorf("dialog %+v, want %q with Cancel focused", c, want)
	}
	d.apply(dialogState{Kind: dialogEnded, Ending: display.Ending{Title: "Title", Reason: "Reason.", Detail: "Detail.", Retry: true}}, now)
	if c, _ = d.content(now); c.title != "Title" || c.body[0] != "Reason." || c.detail != "Detail." || !slices.Equal(c.buttons, []string{"Retry", "OK"}) {
		t.Errorf("ended dialog %+v", c)
	}
	d.apply(dialogState{Kind: dialogConnecting}, now)
	if c, _ = d.content(now); c.title != "Connecting" {
		t.Errorf("dialog %+v, want connecting", c)
	}
	d.apply(dialogState{}, now)
	if d.active() {
		t.Error("the dialog stays after the session is back")
	}
}

// TestChildDialog gives a window dialogs of the broker. Another session
// drops the clipboard snapshot and the sound of the old one. When the
// broker is gone, the window shows a dialog of its own with only OK.
func TestChildDialog(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	g := &childGame{log: log, sound: soundPlayer{log: log}, clip: newClipboardSync(log, false, nil, nil)}
	g.dialog.allowRetry()
	g.handleAudio(EncodeAudio(2, 48000, 16, make([]byte, 400)))
	g.clip.hasSnap, g.clip.lastText = true, "shared"
	g.handleDialog([]byte(`{"kind":1,"here":true}`))
	if !g.dialog.active() || !g.here.Load() || g.sound.player == nil || !g.clip.hasSnap {
		t.Error("a reconnect does not show its dialog, or drops what the session keeps")
	}
	g.handleDialog([]byte(`{"kind":0,"session":1}`))
	if g.dialog.active() || g.here.Load() || g.sound.player != nil || g.clip.hasSnap {
		t.Error("the new session has the old one's dialog, sound or clipboard")
	}
	g.handleDialog([]byte(`{`))
	g.recvLoop(bytes.NewReader(nil))
	c, shown := g.dialog.content(time.Now())
	if !shown || !g.here.Load() || !g.orphaned.Load() || c.body[0] != brokerGone.Reason || !slices.Equal(c.buttons, []string{"OK"}) {
		t.Errorf("without a broker the window shows %+v, %t", c, shown)
	}
}
