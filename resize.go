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
// resize is queued and sent automatically when the channel opens. The
// display channel requests an even width and sides of 200 to 8192
// pixels; the session's size follows that request. A single monitor
// replaces the layout of an earlier [Client.ResizeMulti].
func (c *Client) Resize(width, height int) error {
	control := loadHandler(c, &c.dispHandler)
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	w, h := disp.MonitorSize(int64(width), int64(height))
	return c.requestResize(control, resizeRequest{width: w, height: h})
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

// dispGracePeriod is how long after connecting a resize waits for the DISP
// channel before falling back to a reconnect-based resize.
const dispGracePeriod = 5 * time.Second

// requestResize saves req as the session's size and monitors, so the
// next reactivation or reconnect uses it, then sends it on control, the
// display channel. Until the channel is ready req replaces any queued
// request; without a channel, a single monitor waits for one during
// dispGracePeriod and a layout reconnects at once.
func (c *Client) requestResize(control *disp.Handler, req resizeRequest) error {
	c.resizeMu.Lock()
	c.opts.Width, c.opts.Height = req.width, req.height
	c.opts.Monitors = nil
	if req.monitors != nil {
		c.opts.Monitors = monitorConfigs(req.monitors)
	}
	wait := dispGracePeriod - time.Since(c.connectedAt)
	switch {
	case control == nil && (req.monitors != nil || wait <= 0):
		// Server doesn't support DISP (pre-Win8): reconnect with new dimensions.
		c.pendingResize = resizeRequest{}
		c.resizeMu.Unlock()
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "DISP not available, reconnect-based resize",
			slog.Int("width", int(req.width)), slog.Int("height", int(req.height)))
		go c.resizeViaReconnect()
		return nil
	case control == nil || !control.Ready():
		// Windows can open the DISP channel seconds after the session
		// starts, and sends its capabilities after that. A resize in that
		// window waits instead of reconnecting, which would close Done()
		// and end viewers that treat that as a disconnect.
		c.pendingResize = req
		c.resizeMu.Unlock()
		if control == nil {
			time.AfterFunc(wait, c.resizeAfterGrace)
		}
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "display channel not ready, queuing resize",
			slog.Int("width", int(req.width)), slog.Int("height", int(req.height)), slog.Int("monitors", len(req.monitors)))
		return nil
	}
	c.pendingResize = resizeRequest{} // this request supersedes it
	c.resizeMu.Unlock()
	return c.sendResize(control, req)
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

// takePendingResize returns and clears the queued resize.
func (c *Client) takePendingResize() resizeRequest {
	c.resizeMu.Lock()
	defer c.resizeMu.Unlock()
	req := c.pendingResize
	c.pendingResize = resizeRequest{}
	return req
}

// resizeAfterGrace applies a resize queued during dispGracePeriod when the
// DISP channel never opened. If it did open, its OnReady flush owns the
// resize. The request already saved the size it reconnects with.
func (c *Client) resizeAfterGrace() {
	if c.State() != StateConnected || loadHandler(c, &c.dispHandler) != nil {
		return
	}
	if c.takePendingResize().pending() {
		c.resizeViaReconnect()
	}
}

// ResizeMulti requests a multi-monitor layout change via MS-RDPEDISP.
// Each monitor in the slice describes position, size, and flags. Exactly one
// monitor must have the primary flag (0x01). The box that spans all
// monitors, at the sizes the display channel requests, becomes the
// session's size during reactivation. The layout also replaces
// [Options.Monitors], so that a reconnect announces it. ResizeMulti
// copies monitors, so the caller may reuse the slice.
//
// If the display control channel isn't ready yet, the layout is queued and
// sent automatically when the channel opens.
func (c *Client) ResizeMulti(monitors []disp.MonitorLayout) error {
	control := loadHandler(c, &c.dispHandler)
	if c.State() != StateConnected {
		return ErrNotConnected
	}
	monitors = slices.Clone(monitors)
	width, height, err := c.layoutSize(monitors)
	if err != nil {
		return err
	}
	return c.requestResize(control, resizeRequest{width: width, height: height, monitors: monitors})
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
	if len(monitors) == 0 {
		return 0, 0, fmt.Errorf("%w: no monitors", errMonitorLayout)
	}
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
	if width > math.MaxUint16 || height > math.MaxUint16 {
		return 0, 0, fmt.Errorf("%w: %d monitors span %dx%d", errMonitorLayout, len(monitors), width, height)
	}
	return uint16(width), uint16(height), nil
}
