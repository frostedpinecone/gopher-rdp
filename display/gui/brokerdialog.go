//go:build gui

package gui

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// dialogState is what the broker tells every window about the dialog over
// the session, as the JSON of a MsgDialog. Each message replaces the one
// before it.
type dialogState struct {
	Kind dialogKind `json:"kind"`
	// Here is set for the one window that shows the dialog. The others
	// only dim their screen.
	Here bool `json:"here,omitempty"`
	// Session counts the sessions that Retry started. A window drops what
	// it keeps of the old session when the number changes.
	Session int `json:"session,omitempty"`
	// Attempt, Limit, DelayMS and Error are those of the reconnect attempt
	// that follows, with Attempt 0 before the first.
	Attempt int    `json:"attempt,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	DelayMS int64  `json:"delay,omitempty"`
	Error   string `json:"error,omitempty"`
	// Ending says why the session ended.
	Ending display.Ending `json:"ending,omitzero"`
}

// apply shows the dialog that the broker's state asks for.
func (d *sessionDialog) apply(s dialogState, now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch s.Kind {
	case dialogNone:
		d.kind = dialogNone
	case dialogReconnecting:
		if d.kind != dialogReconnecting {
			d.start(now)
		}
		if s.Attempt > 0 {
			delay := time.Duration(s.DelayMS) * time.Millisecond
			d.attempt = rdp.ReconnectAttempt{Number: s.Attempt, Limit: s.Limit, Delay: delay}
			if s.Error != "" {
				d.attempt.Err = errors.New(s.Error)
			}
			d.dialAt = now.Add(delay)
		}
	case dialogConnecting:
		d.connect()
	case dialogEnded:
		d.show(s.Ending, now)
	}
}

// dialogMail passes the latest dialog state to a child's writer. Unlike
// the messages in the child's queue it is never dropped, only replaced.
type dialogMail struct {
	latest atomic.Pointer[[]byte]
	wake   chan struct{}
}

// put replaces the state that waits for the writer.
func (m *dialogMail) put(msg []byte) {
	m.latest.Store(&msg)
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// take returns the waiting state, or nil if there is none.
func (m *dialogMail) take() []byte {
	if msg := m.latest.Swap(nil); msg != nil {
		return *msg
	}
	return nil
}

// setDialog tells the windows about a dialog, or about its end. s.mu is
// held.
func (s *brokerState) setDialog(state dialogState) {
	state.Session = s.sessions
	s.dialog, s.dialogAt = state, time.Now()
	s.sendDialog()
}

// sendDialog sends the current dialog to every window. The primary one
// shows it, or the first one still open. s.mu is held.
func (s *brokerState) sendDialog() {
	state := s.dialog
	state.DelayMS = max(state.DelayMS-time.Since(s.dialogAt).Milliseconds(), 0)
	s.dialogAt, s.dialog.DelayMS = time.Now(), state.DelayMS
	s.dialogOn = -1
	for i, child := range s.children {
		if !child.exited && (s.dialogOn < 0 || s.monitors[i].Primary) {
			s.dialogOn = i
		}
	}
	for i, child := range s.children {
		state.Here = i == s.dialogOn
		payload, err := json.Marshal(state)
		if err != nil {
			s.log.Error("dialog not sent", "error", err)
			return
		}
		if msg, err := frame(MsgDialog, payload); err == nil {
			child.dialog.put(msg)
		}
	}
}

// childLeft notes that a window closed. If it showed a dialog, another one
// does from now on.
func (s *brokerState) childLeft(idx int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.children[idx].exited = true
	if s.dialog.Kind != dialogNone && s.dialogOn == idx && !s.closing() {
		s.sendDialog()
	}
}

// closing reports whether every window is to close.
func (s *brokerState) closing() bool {
	select {
	case <-s.quit:
		return true
	default:
		return false
	}
}

// connectionDialog shows what a client reports about its connection. It
// has nothing more to say once its session ended.
func (s *brokerState) connectionDialog(client *rdp.Client, state dialogState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.over && client == s.current() {
		s.setDialog(state)
	}
}

// attemptDialog shows a reconnect attempt of client.
func (s *brokerState) attemptDialog(client *rdp.Client, a rdp.ReconnectAttempt) {
	state := dialogState{Kind: dialogReconnecting, Attempt: a.Number, Limit: a.Limit, DelayMS: a.Delay.Milliseconds()}
	if a.Err != nil {
		state.Error = a.Err.Error()
	}
	s.connectionDialog(client, state)
}

// watchEnd shows why client's session ended once it has. A session that
// the program closed without a cause closes the windows.
func (s *brokerState) watchEnd(client *rdp.Client) {
	select {
	case <-client.SessionDone():
	case <-s.quit:
	}
	cause := client.DisconnectCause()
	switch {
	case s.closing():
	case cause == nil:
		s.shutdown()
	default:
		s.endDialog(display.SessionEnding(cause))
	}
}

// endDialog shows the end of a session or of a retry.
func (s *brokerState) endDialog(e display.Ending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	e.Retry = e.Retry && s.retries.allowed
	s.setDialog(dialogState{Kind: dialogEnded, Ending: e})
}

// shutdown closes every window, which ends RunMulti.
func (s *brokerState) shutdown() {
	s.quitOnce.Do(func() { close(s.quit) })
}

// dialogRequest carries out what the user chose in the dialog.
func (s *brokerState) dialogRequest(action dialogAction) {
	switch action {
	case dialogActionCancel:
		s.cancel()
	case dialogActionRetry:
		s.retry()
	case dialogActionClose:
		s.shutdown()
	case dialogActionNone:
	}
}

// cancel stops a retry or a reconnect. A click that arrives once the
// client is connected changes nothing.
func (s *brokerState) cancel() {
	if s.retries.cancel(display.ErrReconnectCanceled) {
		s.retries.failed(display.ErrReconnectCanceled)
		s.endDialog(display.ConnectEnding(display.ErrReconnectCanceled))
		return
	}
	if client := s.current(); client.State() != rdp.StateConnected {
		s.log.Info("reconnect canceled")
		_ = client.CloseWithCause(display.ErrReconnectCanceled) // watchEnd shows it
	}
}

// retry connects a new client with the latest layout that the windows
// asked for. A second request changes nothing.
func (s *brokerState) retry() {
	s.mu.Lock()
	if s.dialog.Kind != dialogEnded || !s.dialog.Ending.Retry {
		s.mu.Unlock()
		return
	}
	s.setDialog(dialogState{Kind: dialogConnecting})
	// The windows take the sizes that the new session starts with.
	s.pending = s.latestLayout()
	s.deferred = nil
	s.adoptPending()
	opts := s.layoutOptions(s.monitors)
	s.mu.Unlock()

	client, err := s.retries.start(&opts)
	if err != nil {
		s.retries.failed(err)
		e := display.ConnectEnding(err)
		e.Retry = false
		s.endDialog(e)
		return
	}
	s.registerBrokerCallbacks(client)
	s.setCurrent(client)
	s.log.Info("connecting again", "width", opts.Width, "height", opts.Height)
	go s.connect(client)
}

// connect connects the client of a retry and shows its session, or why
// there is none.
func (s *brokerState) connect(client *rdp.Client) {
	err := client.Connect()
	if !s.retries.finish(client) {
		return // canceled, or the windows closed
	}
	if err != nil {
		s.retries.failed(err)
		s.endDialog(display.ConnectEnding(err))
		return
	}
	s.clipMu.Lock()
	s.hasClipText, s.lastClipText = false, ""
	s.clipMu.Unlock()
	s.mu.Lock()
	s.over = false
	s.sessions++
	s.setDialog(dialogState{})
	s.mu.Unlock()
	s.catchUp(client) // the connection may be lost again already
	s.sendToAllChildren(MsgResendLocks, nil)
	s.reconnected()
	s.watchEnd(client)
}

// layoutOptions returns the options of the first client with another
// layout.
func (s *brokerState) layoutOptions(monitors []MonitorInfo) rdp.Options {
	opts := s.opts
	size := desktopSize(monitors)
	opts.Width, opts.Height = clampU16(size.X), clampU16(size.Y)
	offX, offY := primaryOriginOffset(monitors)
	opts.Monitors = make([]rdp.MonitorConfig, len(monitors))
	for i, m := range monitors {
		opts.Monitors[i] = rdp.MonitorConfig{X: m.X - offX, Y: m.Y - offY, Width: m.Width, Height: m.Height, Primary: m.Primary}
	}
	return opts
}
