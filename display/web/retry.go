package web

import (
	"errors"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// ViewerOption changes what a viewer does when it cannot connect or loses
// its connection for good.
type ViewerOption func(*failureHandling)

// failureHandling holds what the options of a viewer set.
type failureHandling struct {
	allowRetry bool
	onWaiting  func()
	onFailure  func(error)
}

// newFailureHandling applies options to the defaults.
func newFailureHandling(options []ViewerOption) failureHandling {
	h := failureHandling{onWaiting: func() {}, onFailure: func(error) {}}
	for _, set := range options {
		set(&h)
	}
	return h
}

// AllowRetry keeps a viewer open when it cannot connect, loses its
// connection for good or the user cancels a reconnect. Its tabs then
// offer Retry, which connects a new client with the same options. The
// viewer ends once its tab, or the landing page of several monitors, is
// closed. [display.CanRetry] says which ends offer no Retry. waiting, if
// not nil, is called whenever the viewer starts to
// wait for one.
func AllowRetry(waiting func()) ViewerOption {
	return func(h *failureHandling) {
		h.allowRetry = true
		if waiting != nil {
			h.onWaiting = waiting
		}
	}
}

// OnConnectFailure calls fn with the reason whenever a viewer cannot
// connect, which [rdp.Client.OnDisconnect] does not report. The viewer
// ends only after fn returns.
func OnConnectFailure(fn func(error)) ViewerOption {
	return func(h *failureHandling) { h.onFailure = fn }
}

// errCreateClient marks options that no connection can be made with.
var errCreateClient = errors.New("create RDP client")

// mayRetry reports whether the viewer offers Retry after a session or
// connection attempt ended with cause.
func (h *failureHandling) mayRetry(cause error) bool {
	return h.allowRetry && !errors.Is(cause, errCreateClient) && display.CanRetry(cause)
}

// sessionHost owns the client behind a tab and replaces it on Retry.
type sessionHost interface {
	// currentClient returns the client that is connecting or in a
	// session, or nil.
	currentClient() *rdp.Client
	// retry connects a new client if the host waits for that. The size is
	// the tab's.
	retry(s *monitorSession, width, height int)
	// takeH264 gives the tab H.264, which its page found to decode only
	// after it connected.
	takeH264(s *monitorSession)
	// redraw sends the tab the whole picture again.
	redraw(s *monitorSession)
}

// connectError returns why client failed to connect with err. An attempt
// that the user canceled fails with whatever it was doing.
func connectError(client *rdp.Client, err error) error {
	if cause := client.DisconnectCause(); cause != nil {
		return cause
	}
	return err
}
