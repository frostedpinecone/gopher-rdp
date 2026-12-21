package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// sessionLog reports the first shutdown once, even if the viewer exits
// while the terminal disconnect callback is still pending.
type sessionLog struct {
	once   sync.Once
	done   chan struct{}
	client atomic.Pointer[rdp.Client] // the client watched last
}

// watch keeps temporary connection loss separate from final shutdown.
func (s *sessionLog) watch(client *rdp.Client) {
	s.client.Store(client)
	client.OnDisconnect(func(err error) { s.end(err, "Disconnected") })
	client.OnReconnecting(func() { cliLogf("Connection lost, reconnecting...") })
	client.OnReconnectAttempt(func(a rdp.ReconnectAttempt) { cliLogf("%s", attemptMessage(a)) })
	client.OnReconnected(func() { cliLogf("Reconnected") })
}

// attemptMessage reports when a reconnect attempt dials and the error
// that led to it.
func attemptMessage(a rdp.ReconnectAttempt) string {
	of := ""
	if a.Limit > 0 {
		of = fmt.Sprintf(" of %d", a.Limit)
	}
	return fmt.Sprintf("Reconnect attempt %d%s in %s (last error: %v)", a.Number, of, a.Delay.Round(100*time.Millisecond), a.Err)
}

// finishGUI handles both the connection form and a preconnected viewer.
// Closing the form before connecting is not a disconnect.
func (s *sessionLog) finishGUI(client *rdp.Client, viewerErr error) int {
	if client != nil {
		closeClient(client)
	}
	if viewerErr != nil {
		cliLogf("GUI error: %v", viewerErr)
		return 1
	}
	if client != nil {
		s.end(client.DisconnectCause(), "Disconnected by user (window closed)")
	}
	return 0
}

// cause returns why the watched client's session ended, or nil.
func (s *sessionLog) cause() error {
	if c := s.client.Load(); c != nil {
		return c.DisconnectCause()
	}
	return nil
}

// end writes the final message before waking the terminal session.
func (s *sessionLog) end(cause error, fallback string) {
	s.once.Do(func() {
		cliLogf("%s", endMessage(cause, fallback))
		close(s.done)
	})
}

// endMessage keeps the server's numeric reason and any unrecognized
// errors.
func endMessage(cause error, fallback string) string {
	if cause == nil {
		return fallback
	}
	if mcs, ok := errors.AsType[*rdp.MCSDisconnectError](cause); ok {
		switch mcs.Reason {
		case 1:
			return "Disconnected by server (provider-initiated, reason=1)"
		case 3:
			return "Disconnected by server (user-requested, reason=3)"
		}
	}
	switch {
	case errors.Is(cause, display.ErrDisconnectShortcut):
		return "Disconnected by user (Right Ctrl+F4)"
	case errors.Is(cause, display.ErrReconnectCanceled):
		return "Disconnected by user (reconnect canceled)"
	case errors.Is(cause, rdp.ErrDisconnected):
		if detail, ok := strings.CutPrefix(cause.Error(), rdp.ErrDisconnected.Error()); ok {
			return "Disconnected by server" + detail
		}
	}
	return "Disconnected: " + cause.Error()
}
