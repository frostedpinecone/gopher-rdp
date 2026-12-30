package web

import (
	"log/slog"
	"sync/atomic"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// watchRecovery tells a viewer's tabs when the client starts recovering
// a lost connection, of each attempt and when the connection is back, and
// then redraws the desktop. Before a loss it tells them when the server's
// computer stops acknowledging what the client sends and answers again.
// The recovery callbacks already set, such as the CLI's, run first.
// tabs calls notify for each open tab. resized gets the new connection's
// desktop size before the tabs hear that it is back: the reconnect may
// have been the client's way to resize, which reports no size itself.
func watchRecovery(client *rdp.Client, tabs func(notify func(browserControls)), resized func(w, h int), redraw func()) {
	lost := client.GetOnReconnecting()
	client.OnReconnecting(func() {
		if lost != nil {
			lost()
		}
		tabs(func(b browserControls) { b.status(statusReconnecting) })
	})
	tried := client.GetOnReconnectAttempt()
	client.OnReconnectAttempt(func(a rdp.ReconnectAttempt) {
		if tried != nil {
			tried(a)
		}
		tabs(func(b browserControls) { b.attempt(a) })
	})
	stall := client.GetOnStall()
	client.OnStall(func(stalled bool) {
		if stall != nil {
			stall(stalled)
		}
		tabs(func(b browserControls) { b.stall(stalled) })
	})
	back := client.GetOnReconnected()
	client.OnReconnected(func() {
		if back != nil {
			back()
		}
		resized(client.FramebufferDims())
		tabs(func(b browserControls) { b.status(statusConnected) })
		redraw()
	})
}

// redrawDesktop returns a function that asks the server to repaint the
// whole desktop, at the size of the client's current connection.
func redrawDesktop(client *rdp.Client, log *slog.Logger) func() {
	return func() {
		w, h := client.FramebufferDims()
		if err := client.RefreshRect(0, 0, w, h); err != nil {
			log.Debug("RefreshRect after recovery failed", "error", err)
		}
	}
}

// currentTab is the open tab of a single-tab viewer; a reloaded page
// replaces it.
type currentTab struct {
	session atomic.Pointer[monitorSession]
}

// tabs calls notify for the open tab, if there is one.
func (t *currentTab) tabs(notify func(browserControls)) {
	if s := t.session.Load(); s != nil {
		notify(s.browserControls)
	}
}

// resize tells the open tab the desktop's size.
func (t *currentTab) resize(width, height int) {
	t.tabs(func(b browserControls) { b.resize(width, height) })
}
