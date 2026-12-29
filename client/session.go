package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display"
)

// sessionLog reports each session's shutdown once, even if the viewer
// exits while the terminal disconnect callback is still pending.
type sessionLog struct {
	once      sync.Once                  // closes done
	done      chan struct{}              // closed at the first shutdown
	client    atomic.Pointer[rdp.Client] // the client watched last
	stats     time.Duration              // the -stats interval, 0 without
	setupStop *stopSignal                // interrupts the initial direct connection only

	mu       sync.Mutex
	reported bool  // the end of the last client's session is
	failure  error // why the last client could not connect

	stopping atomic.Bool // the program is ending: a viewer's offer of Retry is not announced
}

// stopSignal watches for the signals that ask the program to end.
type stopSignal struct {
	done chan struct{} // closed at the first of them
	got  atomic.Value  // that signal, an os.Signal
}

// watchStopSignals waits for SIGINT or SIGTERM. The first one closes
// done and ends the watch, so that a second one ends the program at
// once, as it does without a watch.
func watchStopSignals() *stopSignal {
	s := &stopSignal{done: make(chan struct{})}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-signals
		signal.Stop(signals)
		s.take(sig)
	}()
	return s
}

// take notes the signal that ends the program.
func (s *stopSignal) take(sig os.Signal) {
	s.got.Store(sig)
	close(s.done)
}

// line returns the message for a session that the signal ended, or
// otherwise, the message for one that ended without a signal.
func (s *stopSignal) line(otherwise string) string {
	if sig, ok := s.got.Load().(os.Signal); ok {
		return fmt.Sprintf("Disconnected (%s)", sig)
	}
	return otherwise
}

// errSetupStopped distinguishes an interrupted dial or handshake from
// a failed connection, even if a signal arrives during failure cleanup.
var errSetupStopped = errors.New("connection setup interrupted")

// connect waits for setup or a stop request. The connection form owns
// its own cancellation and calls this with a nil signal. A direct run
// always joins Connect before handing over to the viewer or returning.
func (s *stopSignal) connect(client *rdp.Client) error {
	if s == nil {
		return client.Connect()
	}
	select {
	case <-s.done:
		closeClient(client)
		return errSetupStopped
	default:
	}
	result := make(chan error, 1)
	go func() { result <- client.Connect() }()
	select {
	case err := <-result:
		return err
	case <-s.done:
		// The first close wins. A failure that already ended this
		// attempt retains its real error.
		_ = client.CloseWithCause(errSetupStopped)
		err := <-result
		if errors.Is(client.DisconnectCause(), errSetupStopped) {
			return errSetupStopped
		}
		return err
	}
}

// watch keeps temporary connection loss separate from final shutdown. A
// viewer's Retry watches another client, after reporting an end of the
// last one that no callback did, such as a cancel.
func (s *sessionLog) watch(client *rdp.Client) {
	if cause := s.cause(); cause != nil {
		s.end(cause, "")
	}
	s.mu.Lock()
	s.client.Store(client)
	s.reported, s.failure = false, nil
	s.mu.Unlock()
	client.OnDisconnect(func(err error) {
		if s.client.Load() == client {
			s.end(err, "Disconnected")
		}
	})
	client.OnReconnecting(func() { cliLogf("Connection lost, reconnecting...") })
	client.OnReconnectAttempt(func(a rdp.ReconnectAttempt) { cliLogf("%s", attemptMessage(a)) })
	client.OnReconnected(func() { cliLogf("Reconnected") })
	if s.stats > 0 {
		client.TimeShownFrames(true)
		go logStats(client, s.stats)
	}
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
// Closing the form before connecting is not a disconnect. The session it
// reports is that of the client watched last, which Retry may have created.
// closed is the message for a session that the viewer's end closed.
func (s *sessionLog) finishGUI(client *rdp.Client, viewerErr error, closed string) int {
	if client != nil {
		closeClient(client)
		client = s.client.Load()
		closeClient(client)
	}
	if viewerErr != nil {
		cliLogf("GUI error: %v", viewerErr)
		return 1
	}
	if client != nil {
		s.end(client.DisconnectCause(), closed)
	}
	return 0
}

// stop ends the watched client's session because the program is ending:
// it reports it with line first, so that what the viewer makes of the
// closed session, such as an offer of Retry, is not announced.
func (s *sessionLog) stop(line string) {
	s.stopping.Store(true)
	client := s.client.Load()
	if client == nil {
		return
	}
	s.end(client.DisconnectCause(), line)
	closeClient(client)
}

// cause returns why the watched client's session ended, or nil.
func (s *sessionLog) cause() error {
	if c := s.client.Load(); c != nil {
		return c.DisconnectCause()
	}
	return nil
}

// end writes the session's final message before waking the terminal
// session.
func (s *sessionLog) end(cause error, fallback string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reported {
		return
	}
	s.reported = true
	cliLogf("%s", endMessage(cause, fallback))
	if client := s.client.Load(); s.stats > 0 && client != nil {
		total := client.Stats()
		cliLogf("Stats of the session: %s", statsLine(&total, 0))
	}
	s.once.Do(func() { close(s.done) })
}

// connectFailed reports why a web viewer could not connect.
func (s *sessionLog) connectFailed(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reported, s.failure = true, err
	if errors.Is(err, display.ErrReconnectCanceled) {
		cliLogf("Connecting canceled by user")
		return
	}
	cliLogf("Connection failed: %s", strings.TrimPrefix(err.Error(), "connection failed: "))
}

// waiting says how to go on once a web viewer offers Retry.
func (s *sessionLog) waiting() {
	if s.stopping.Load() {
		return
	}
	s.end(s.cause(), "Disconnected")
	cliLogf("Press Retry in the browser to connect again, or close the page to stop")
}

// exitCode returns 1 if the last session could not start or was lost,
// and 0 if the user or the server ended it.
func (s *sessionLog) exitCode() int {
	s.mu.Lock()
	cause := s.failure
	s.mu.Unlock()
	if cause == nil {
		cause = s.cause()
		if errors.Is(cause, rdp.ErrDisconnected) && !errors.Is(cause, rdp.ErrReconnectFailed) {
			return 0
		}
	}
	if cause == nil || errors.Is(cause, display.ErrReconnectCanceled) {
		return 0
	}
	return 1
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
