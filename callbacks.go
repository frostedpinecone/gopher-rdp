package rdp

import (
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/dvc"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// loadCallback reads a callback field under cbMu, so viewers may replace
// callbacks while the session's goroutines run.
func loadCallback[T any](c *Client, field *T) T {
	c.cbMu.RLock()
	defer c.cbMu.RUnlock()
	return *field
}

// loadHandler reads a channel handler for a public method, which can run
// while the connection creates the handler or a reconnect clears it.
func loadHandler[T any](c *Client, field *T) T {
	c.handlerMu.RLock()
	defer c.handlerMu.RUnlock()
	return *field
}

// storeHandler sets a channel handler that public methods read with
// [loadHandler].
func storeHandler[T any](c *Client, field *T, handler T) {
	c.handlerMu.Lock()
	*field = handler
	c.handlerMu.Unlock()
}

// OnBitmap sets the callback for bitmap updates. The client draws bitmap
// updates and drawing orders into its framebuffer whether or not a
// callback is set, so a viewer that sets one after Connect can start from
// FramebufferTopDown.
func (c *Client) OnBitmap(fn func(*BitmapUpdate)) {
	c.cbMu.Lock()
	c.onBitmap = fn
	c.cbMu.Unlock()
}

// OnStridedBitmap sets the callback for EGFX bitmap updates with
// strided surface data. Data points directly into the surface buffer;
// the callback must not retain it. stride is the byte offset between
// consecutive rows (may be wider than w*4). This is only called for GFX
// pipeline updates. Non-GFX updates still use OnBitmap.
func (c *Client) OnStridedBitmap(fn func(x, y, w, h int, data []byte, stride int)) {
	c.cbMu.Lock()
	c.onStridedBitmap = fn
	c.cbMu.Unlock()
}

// OnH264Frame sets the callback for H.264 pass-through frames.
// When set, the client advertises AVC support in EGFX capabilities
// and forwards raw H.264 NAL units instead of decoding them.
// Set it before Connect, or call RestartGraphics after a change.
func (c *Client) OnH264Frame(fn func(*egfx.H264Frame)) {
	c.cbMu.Lock()
	c.onH264Frame = fn
	c.cbMu.Unlock()
}

// OnBeginPaint sets the callback invoked before a batch of display updates
// (an EGFX frame flush, every update of a fast-path packet, or a slow-path
// bitmap or order update). The display can acquire a lock here so that all
// per-rect bitmap callbacks within the batch are applied atomically.
func (c *Client) OnBeginPaint(fn func()) {
	c.cbMu.Lock()
	c.onBeginPaint = fn
	c.cbMu.Unlock()
}

// OnEndPaint sets the callback invoked after all updates in a batch have
// been emitted. The display should release any lock acquired in OnBeginPaint.
func (c *Client) OnEndPaint(fn func()) {
	c.cbMu.Lock()
	c.onEndPaint = fn
	c.cbMu.Unlock()
}

// OnPaint sets the OnBeginPaint and OnEndPaint callbacks together. A
// batch calls the end callback that was set with the begin callback it
// started with, even if either is replaced during the batch; the
// replacements take effect at the next batch. Use OnPaint to replace
// both from another goroutine while the session draws, so that no batch
// starts with one old callback and one new.
func (c *Client) OnPaint(begin, end func()) {
	c.cbMu.Lock()
	c.onBeginPaint, c.onEndPaint = begin, end
	c.cbMu.Unlock()
}

// beginPaint calls the OnBeginPaint callback unless a paint is already
// open, and keeps the OnEndPaint callback set with it for endPaint.
// Nested calls, such as the bitmap and order handlers inside a fast-path
// PDU, only count, so that the outermost endPaint closes it.
func (c *Client) beginPaint() {
	c.paintDepth++
	if c.paintDepth > 1 {
		return
	}
	c.stats.beginFrame()
	c.cbMu.RLock()
	begin, end := c.onBeginPaint, c.onEndPaint
	c.cbMu.RUnlock()
	if begin != nil {
		c.paintEnd = end
		begin()
	}
}

// endPaint calls the end callback kept by the outermost beginPaint, if
// that call opened a paint.
func (c *Client) endPaint() {
	c.paintDepth--
	if c.paintDepth > 0 {
		return
	}
	end := c.paintEnd
	c.paintEnd = nil
	if end != nil {
		end()
	}
	c.stats.endFrame()
}

// OnPointer sets the callback for pointer (cursor) updates. Shapes use
// cache indexes below [caps.PointerCacheSize]. A cached pointer comes as
// the update its shape first came in, so a viewer can reuse what it made
// from it; the update must not be changed.
//
// When the session has already shown a pointer, OnPointer calls fn with
// it before returning, on the goroutine that calls OnPointer, so that a
// viewer set after Connect shows the current cursor. Updates that arrive
// meanwhile wait for that call and follow it. A reconnect gives the new
// connection the default pointer until its server shows another.
func (c *Client) OnPointer(fn func(*PointerUpdate)) {
	var l *pointerListener
	if fn != nil {
		l = &pointerListener{fn: fn}
		l.mu.Lock()
		defer l.mu.Unlock()
	}
	c.cbMu.Lock()
	c.onPointer = l
	current := c.pointer
	c.cbMu.Unlock()
	if l != nil && current != nil {
		fn(current)
	}
}

// OnResize sets the callback invoked after the server completes a
// session resize (deactivation/reactivation) or resets the graphics
// pipeline, and after connecting when the server chose another desktop
// size than the one requested. The width and height are the server's,
// in pixels.
func (c *Client) OnResize(fn func(width, height int)) {
	c.cbMu.Lock()
	c.onResize = fn
	c.cbMu.Unlock()
}

// OnResizeError reports a queued resize that failed when display
// capabilities arrived. The callback runs on the reader after the
// request has been discarded and can submit a replacement. Immediate
// errors are returned by [Client.Resize] or [Client.ResizeMulti].
func (c *Client) OnResizeError(fn func(error)) {
	c.cbMu.Lock()
	c.onResizeError = fn
	c.cbMu.Unlock()
}

// OnDynChannel sets the callback for dynamic channel setup. The client
// refuses duplicate live channel IDs before calling it.
func (c *Client) OnDynChannel(fn func(name string, ch *dvc.DynChannel)) {
	c.cbMu.Lock()
	c.onDynChannel = fn
	c.cbMu.Unlock()
}

// OnDisconnect sets the callback for a terminal disconnect. With automatic
// reconnect enabled it reports exhausted retries, or the original failure
// if the server ends or redirects the session, refuses credentials or
// lacks support for the saved monitor layout, or if the certificate
// verifier rejects the server. [Client.SessionDone] closes first.
// Local Close and initial Connect failures are silent.
func (c *Client) OnDisconnect(fn func(error)) {
	c.cbMu.Lock()
	c.onDisconnect = fn
	c.cbMu.Unlock()
}

// OnReconnecting sets the callback fired once per recovery, including
// reconnect-based resizes. [Client.Done] closes before the callback.
// Return promptly so that the first attempt can start.
func (c *Client) OnReconnecting(fn func()) {
	c.cbMu.Lock()
	c.onReconnecting = fn
	c.cbMu.Unlock()
}

// ReconnectAttempt describes an attempt of automatic recovery that is
// about to wait. A reconnect-based resize makes no such attempts.
type ReconnectAttempt struct {
	Number int           // counts from 1 in each recovery
	Limit  int           // [Options.MaxReconnectAttempts], 0 for no limit
	Delay  time.Duration // wait before dialing, from when the callback returns
	Err    error         // the loss, or the previous attempt's failure
}

// OnReconnectAttempt sets the callback fired before each attempt of a
// recovery waits, after [Client.OnReconnecting]. The first wait is up to
// a second, and each later one up to twice as long, at most 30 seconds.
// Return promptly: the wait starts when the callback returns.
func (c *Client) OnReconnectAttempt(fn func(ReconnectAttempt)) {
	c.cbMu.Lock()
	c.onReconnectTry = fn
	c.cbMu.Unlock()
}

// OnReconnected sets the callback fired when a replacement is ready.
// The reader is already running. A loss before the announcement can
// skip this callback. The next OnReconnecting or OnDisconnect waits
// for this callback to return, even if [Client.Done] closes sooner.
func (c *Client) OnReconnected(fn func()) {
	c.cbMu.Lock()
	c.onReconnected = fn
	c.cbMu.Unlock()
}

// OnStall sets the callback fired with true when the server's computer
// has left what the client sent unacknowledged for about two seconds,
// and with false when it answers again or the connection ends. With an
// [Options.HeartbeatTimeout] under eight seconds the wait is a quarter of
// it. The callback needs the heartbeat and Linux, and never fires
// elsewhere. A loss shows only while the client has something to send,
// such as input or the heartbeat's keep-alive. A server that hangs while
// its computer still acknowledges stays unseen. Return promptly: a
// reconnect waits for the callback.
func (c *Client) OnStall(fn func(stalled bool)) {
	c.cbMu.Lock()
	c.onStall = fn
	c.cbMu.Unlock()
}

// GetOnStall returns the current stall callback.
func (c *Client) GetOnStall() func(stalled bool) { return loadCallback(c, &c.onStall) }

// Stalled reports whether the connection counts as not responding, as
// the [Client.OnStall] callback was last told.
func (c *Client) Stalled() bool { return c.stalled.Load() }

// GetOnDisconnect returns the current disconnect callback.
func (c *Client) GetOnDisconnect() func(error) { return loadCallback(c, &c.onDisconnect) }

// GetOnReconnecting returns the current reconnecting callback.
func (c *Client) GetOnReconnecting() func() { return loadCallback(c, &c.onReconnecting) }

// GetOnReconnectAttempt returns the current reconnect attempt callback.
func (c *Client) GetOnReconnectAttempt() func(ReconnectAttempt) {
	return loadCallback(c, &c.onReconnectTry)
}

// GetOnReconnected returns the current reconnected callback.
func (c *Client) GetOnReconnected() func() { return loadCallback(c, &c.onReconnected) }
