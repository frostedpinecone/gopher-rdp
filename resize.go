package rdp

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// Resize requests the server to change the session resolution dynamically
// via MS-RDPEDISP. If the display control channel isn't ready yet, the
// resize waits for capabilities. Without a display channel, the client
// reconnects once the connection is five seconds old. The
// display channel requests an even width and sides of 200 to 8192
// pixels. The active size changes when the server responds. A single monitor
// replaces the layout of an earlier [Client.ResizeMulti]. A failure
// sending a queued request is reported to [Client.OnResizeError].
func (c *Client) Resize(width, height int) error {
	done := c.Done()
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	w, h := disp.MonitorSize(int64(width), int64(height))
	return c.requestResize(done, resizeRequest{width: w, height: h})
}

// resizeRequest is a layout for the display channel: one width×height
// monitor, or monitors spanning width×height when monitors is not nil.
type resizeRequest struct {
	width, height uint16
	monitors      []disp.MonitorLayout
}

// pending reports whether r holds a request.
func (r resizeRequest) pending() bool {
	return r.width > 0 || r.monitors != nil
}

// allowedBy checks for an offer that arrived just before the connection
// was lost, before its ready callback could flush the queue.
func (r resizeRequest) allowedBy(control *disp.Handler) bool {
	if control == nil {
		return true
	}
	caps := control.Caps()
	if caps == nil {
		return true
	}
	monitors := r.monitors
	if monitors == nil {
		monitors = []disp.MonitorLayout{{Flags: disp.MonitorLayoutPrimary, Width: uint32(r.width), Height: uint32(r.height)}}
	}
	return caps.ValidateLayout(monitors) == nil
}

// dispGracePeriod is how long after connecting a resize waits for the DISP
// channel before falling back to a reconnect-based resize.
const dispGracePeriod = 5 * time.Second

// requestResize orders a request with the display channel's first flush.
// Check the connection again after waiting for a previous write. The
// reader can keep painting the current desktop while the request waits.
func (c *Client) requestResize(done <-chan struct{}, req resizeRequest) error {
	c.resizeMu.Lock()
	c.closeMu.Lock()
	if c.done != done || c.State() != StateConnected {
		c.closeMu.Unlock()
		c.resizeMu.Unlock()
		return ErrNotConnected
	}
	control := loadHandler(c, &c.dispHandler)
	if control == nil || !control.Ready() {
		// Capabilities may rule this request out. Leave the last
		// usable layout intact until we can send the new one.
		arm := control == nil && (c.resizeTimer == nil || c.pendingResize.monitors != nil || req.monitors != nil)
		c.pendingResize = req
		if arm {
			c.resizeAfterGrace()
		}
		c.closeMu.Unlock()
		c.resizeMu.Unlock()
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "display channel not ready, queuing resize",
			slog.Int("width", int(req.width)), slog.Int("height", int(req.height)), slog.Int("monitors", len(req.monitors)))
		return nil
	}
	c.closeMu.Unlock()
	defer c.resizeMu.Unlock()
	if err := c.sendResize(control, req); err != nil {
		return err
	}
	c.closeMu.Lock()
	if c.done == done {
		c.takePendingResize()
		c.saveResize(req)
	}
	c.closeMu.Unlock()
	return nil
}

// saveResize records the layout for the next Connect Initial under closeMu.
func (c *Client) saveResize(req resizeRequest) {
	c.requestedWidth, c.requestedHeight = req.width, req.height
	c.opts.Monitors = nil
	if req.monitors != nil {
		c.opts.Monitors = monitorConfigs(req.monitors)
	}
}

// sendResize sends req on the display channel, a single monitor with
// the session's DPI scale when it has one.
func (c *Client) sendResize(control *disp.Handler, req resizeRequest) error {
	var err error
	switch {
	case req.monitors != nil:
		err = control.ResizeMulti(req.monitors)
	case c.opts.DesktopScaleFactor > 0:
		err = control.ResizeWithDPI(uint32(req.width), uint32(req.height), c.opts.DesktopScaleFactor, c.opts.DeviceScaleFactor)
	default:
		err = control.Resize(uint32(req.width), uint32(req.height))
	}
	if err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "resize send error", slog.Any("err", err))
	}
	return err
}

// stopResizeTimer retires the current fallback under closeMu.
func (c *Client) stopResizeTimer() {
	if c.resizeTimer != nil {
		c.resizeTimer.Stop()
		c.resizeTimer = nil
	}
}

// takePendingResize retires the queue and its fallback under closeMu.
func (c *Client) takePendingResize() resizeRequest {
	c.stopResizeTimer()
	req := c.pendingResize
	c.pendingResize = resizeRequest{}
	return req
}

// resizeAfterGrace arms one fallback under closeMu. Further single
// requests share the connection's deadline. A multi-monitor layout
// without display control needs an immediate reconnect.
func (c *Client) resizeAfterGrace() {
	if !c.pendingResize.pending() {
		return
	}
	wait := time.Until(c.connectedAt.Add(dispGracePeriod))
	if c.pendingResize.monitors != nil {
		wait = 0
	}
	c.stopResizeTimer()
	var timer *time.Timer
	timer = time.AfterFunc(wait, func() {
		c.resizeMu.Lock()
		c.closeMu.Lock()
		reconnect := c.claimResize(timer)
		c.closeMu.Unlock()
		c.resizeMu.Unlock()
		if reconnect {
			c.resizeViaReconnect()
		}
	})
	c.resizeTimer = timer
}

// claimResize runs under closeMu. Stop cannot recall an already running
// callback. Only the current timer can retire this connection and take
// its request, and only while there is no display channel.
func (c *Client) claimResize(timer *time.Timer) bool {
	if c.resizeTimer != timer || c.State() != StateConnected || loadHandler(c, &c.dispHandler) != nil {
		return false
	}
	c.reconnecting = true
	c.setState(StateDisconnected)
	c.closeDone()
	return true
}

// A resize must also fit Client Monitor Data on a reconnect
// (MS-RDPBCGR 2.2.1.3.6).
const (
	maxResizeMonitors = 16
	maxResizeSpan     = 32766
)

// ResizeMulti requests a multi-monitor layout change via MS-RDPEDISP.
// Each monitor in the slice describes position, size, and flags. Exactly one
// monitor must have the primary flag (0x01) and be at (0,0). Up to 16
// monitors may span at most 32766 pixels on either axis. ResizeMulti
// copies monitors, so the caller may reuse the slice. The client saves
// the layout in [Options.Monitors] after sending it or when reconnecting
// to request it. The server determines the active size.
//
// An open display channel sends the latest layout when capabilities
// arrive. Without a display channel, the client reconnects immediately.
// A failure sending a queued request is reported to [Client.OnResizeError].
func (c *Client) ResizeMulti(monitors []disp.MonitorLayout) error {
	done := c.Done()
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	if len(monitors) > maxResizeMonitors {
		return fmt.Errorf("%w: %d monitors exceed the limit of %d", errMonitorLayout, len(monitors), maxResizeMonitors)
	}
	if err := disp.ValidatePrimary(monitors); err != nil {
		return err
	}
	monitors = slices.Clone(monitors)
	width, height, err := c.layoutSize(monitors)
	if err != nil {
		return err
	}
	return c.requestResize(done, resizeRequest{width: width, height: height, monitors: monitors})
}

// monitorConfigs returns a display channel layout as the monitors a
// connection announces, at the sizes the display channel requests.
// Their scale is not part of that announcement.
func monitorConfigs(monitors []disp.MonitorLayout) []MonitorConfig {
	configs := make([]MonitorConfig, len(monitors))
	for i, m := range monitors {
		w, h := disp.MonitorSize(int64(m.Width), int64(m.Height))
		configs[i] = MonitorConfig{
			X: int(m.Left), Y: int(m.Top), Width: int(w), Height: int(h),
			Primary: m.Flags&disp.MonitorLayoutPrimary != 0,
		}
	}
	return configs
}

// layoutSize gives monitors without their own DPI scale the session's
// scale and returns the size of the desktop they span, at the sizes the
// display channel requests.
func (c *Client) layoutSize(monitors []disp.MonitorLayout) (uint16, uint16, error) {
	left, top := int64(math.MaxInt64), int64(math.MaxInt64)
	right, bottom := int64(math.MinInt64), int64(math.MinInt64)
	for i := range monitors {
		m := &monitors[i]
		if c.opts.DesktopScaleFactor > 0 && m.DesktopScaleFactor == 0 {
			m.DesktopScaleFactor = c.opts.DesktopScaleFactor
		}
		if c.opts.DeviceScaleFactor > 0 && m.DeviceScaleFactor == 0 {
			m.DeviceScaleFactor = c.opts.DeviceScaleFactor
		}
		w, h := disp.MonitorSize(int64(m.Width), int64(m.Height))
		left, top = min(left, int64(m.Left)), min(top, int64(m.Top))
		right, bottom = max(right, int64(m.Left)+int64(w)), max(bottom, int64(m.Top)+int64(h))
	}
	width, height := right-left, bottom-top
	if width > maxResizeSpan || height > maxResizeSpan {
		return 0, 0, fmt.Errorf("%w: %d monitors span %dx%d", errMonitorLayout, len(monitors), width, height)
	}
	return uint16(width), uint16(height), nil
}
