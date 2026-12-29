//go:build gui

package gui

import (
	"context"
	"image"
	"log/slog"
	"math"
	"sync"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/hajimehoshi/ebiten/v2"
)

// Option changes what a viewer does after it lost its connection, or
// when it ends.
type Option func(*retryOptions)

// retryOptions holds what the options of a viewer set.
type retryOptions struct {
	allowed bool
	watch   func(*rdp.Client)
	failed  func(error)
	stop    <-chan struct{} // closed to end the viewer; nil for never
}

// stopped reports whether the viewer was asked to end.
func (o *retryOptions) stopped() bool {
	select {
	case <-o.stop:
		return true
	default:
		return false
	}
}

// newRetryOptions applies options to the defaults.
func newRetryOptions(options []Option) retryOptions {
	o := retryOptions{watch: func(*rdp.Client) {}, failed: func(error) {}}
	for _, set := range options {
		set(&o)
	}
	return o
}

// AllowRetry adds Retry to the dialog about a lost connection. It connects
// a new client with the options of the first one, at the window's size,
// which the viewer closes with the window. watch, if not nil, sees each
// new client before it connects, for example to set its session callbacks.
// [display.CanRetry] says after which ends the dialog has Retry.
func AllowRetry(watch func(*rdp.Client)) Option {
	return func(o *retryOptions) {
		o.allowed = true
		if watch != nil {
			o.watch = watch
		}
	}
}

// OnConnectFailure calls fn with the reason whenever Retry cannot connect,
// which [rdp.Client.OnDisconnect] does not report.
func OnConnectFailure(fn func(error)) Option {
	return func(o *retryOptions) { o.failed = fn }
}

// StopOn ends the viewer once stop is closed, as closing its windows
// does: for a program that was asked to end, such as by SIGINT.
func StopOn(stop <-chan struct{}) Option {
	return func(o *retryOptions) { o.stop = stop }
}

// retrier creates the clients of a viewer's Retry, one at a time.
type retrier struct {
	retryOptions

	mu         sync.Mutex
	connecting *rdp.Client // the client that is connecting
	created    *rdp.Client // the last client
}

// start returns a new client for the caller to connect, which the viewer's
// caller has seen.
func (r *retrier) start(opts *rdp.Options) (*rdp.Client, error) {
	client, err := rdp.NewClient(opts.Clone())
	if err != nil {
		return nil, err
	}
	r.watch(client)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.connecting, r.created = client, client
	return client, nil
}

// finish ends the attempt of a client whose Connect returned, and reports
// whether it still counts: not after a cancel.
func (r *retrier) finish(client *rdp.Client) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if client != r.connecting {
		return false
	}
	r.connecting = nil
	return true
}

// cancel closes the client that is connecting with cause, and reports
// whether there was one.
func (r *retrier) cancel(cause error) bool {
	r.mu.Lock()
	client := r.connecting
	r.connecting = nil
	r.mu.Unlock()
	if client == nil {
		return false
	}
	_ = client.CloseWithCause(cause)
	return true
}

// close closes the last client. The viewer's first one belongs to its
// caller.
func (r *retrier) close() error {
	r.mu.Lock()
	client := r.created
	r.connecting = nil
	r.mu.Unlock()
	if client == nil {
		return nil
	}
	return client.Close()
}

// sessionWindow is the game of a single-window viewer: the current
// session's, which Retry replaces.
type sessionWindow struct {
	*game
	opts    rdp.Options
	retries *retrier
	size    image.Point        // the window's size in session pixels
	results chan connectResult // of the clients that retry connected
	closed  chan struct{}      // closed with the window
}

// newSessionWindow returns the window's game for the session g, whose
// client connected with opts.
func newSessionWindow(g *game, opts *rdp.Options, options retryOptions) *sessionWindow {
	w := &sessionWindow{game: g, opts: *opts, retries: &retrier{retryOptions: options},
		results: make(chan connectResult, 1), closed: make(chan struct{})}
	w.adopt(g)
	return w
}

// adopt makes g the window's current session.
func (w *sessionWindow) adopt(g *game) {
	w.game = g
	g.window = w
	if w.retries.allowed {
		g.dialog.allowRetry()
	}
}

// Update takes over the session of a finished retry, then runs the
// current one. It ends the window once the viewer was asked to end.
func (w *sessionWindow) Update() error {
	if w.retries.stopped() {
		return ebiten.Termination
	}
	select {
	case r := <-w.results:
		w.receive(r)
	default:
	}
	return w.game.Update()
}

// LayoutF notes the window's size for a retry.
func (w *sessionWindow) LayoutF(outsideWidth, outsideHeight float64) (float64, float64) {
	scale := w.scale()
	w.size = image.Pt(int(math.Round(outsideWidth*scale)), int(math.Round(outsideHeight*scale)))
	return w.game.LayoutF(outsideWidth, outsideHeight)
}

// retry connects a new client in the background, at the window's size.
// The dialog shows that until receive gets the result.
func (w *sessionWindow) retry() {
	opts := w.opts
	size := w.size
	opts.Width, opts.Height = clampSessionSize(size.X), clampSessionSize(size.Y)
	client, err := w.retries.start(&opts)
	if err != nil {
		w.retries.failed(err)
		w.dialog.connectFailed(err, false, time.Now())
		return
	}
	w.dialog.connecting()
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "connecting again",
		slog.Int("width", int(opts.Width)), slog.Int("height", int(opts.Height)))
	go func() {
		r := connectResult{client: client, err: client.Connect()}
		if r.err == nil {
			// Register the viewer's callbacks at once, so that no update that
			// arrives before the next tick is lost.
			r.session = newGame(client, &opts, int(opts.Width), int(opts.Height))
			// The window may have another size by now.
			r.session.resizing.last = size
		}
		select {
		case w.results <- r:
		case <-w.closed:
			if r.session != nil {
				r.session.closeInput()
				r.session.sound.close()
			}
		}
	}()
}

// receive shows the session of a retry that connected, or why it did not.
// The result of a canceled one, which already showed that, is dropped.
func (w *sessionWindow) receive(r connectResult) {
	switch {
	case !w.retries.finish(r.client):
		if r.session != nil {
			r.session.closeInput()
			r.session.sound.close()
		}
	case r.err != nil:
		w.retries.failed(r.err)
		w.dialog.connectFailed(r.err, true, time.Now())
	default:
		r.session.takeOver(w.game)
		w.adopt(r.session)
	}
}

// close closes the last client that retry created.
func (w *sessionWindow) close() {
	w.dismissDrop()
	w.closeInput()
	close(w.closed)
	w.logError("RDP close failed", w.retries.close())
}

// takeOver moves what belongs to the window from the session old to g,
// and stops the old session's sound.
func (g *game) takeOver(old *game) {
	g.grab = old.grab
	g.view = old.view
	old.closeInput()
	old.sound.close()
}
