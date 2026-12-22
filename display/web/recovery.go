package web

import (
	"log/slog"
	"sync/atomic"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// Values of a [wsMsgStatus] message.
const (
	statusConnected    byte = 0 // the connection is back
	statusReconnecting byte = 1 // the client is retrying a lost connection
)

// watchRecovery tells a viewer's tabs when the client starts and ends
// recovering a lost connection, and redraws the desktop once it has.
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
