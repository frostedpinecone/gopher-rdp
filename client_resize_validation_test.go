package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// TestResizeInvalidReplacement checks the queue both before display
// control opens and while the channel waits for capabilities.
func TestResizeInvalidReplacement(t *testing.T) {
	primary := disp.MonitorLayout{Flags: disp.MonitorLayoutPrimary, Width: 800, Height: 600}
	many := make([]disp.MonitorLayout, 17)
	many[0] = primary
	for i := 1; i < len(many); i++ {
		many[i] = disp.MonitorLayout{Left: int32(i * 800), Width: 800, Height: 600}
	}
	for _, tc := range []struct {
		name   string
		layout []disp.MonitorLayout
		want   error
	}{
		{"missing", []disp.MonitorLayout{{Width: 800, Height: 600}}, ErrMonitorPrimaryCount},
		{"two", []disp.MonitorLayout{primary, primary}, ErrMonitorPrimaryCount},
		{"left", []disp.MonitorLayout{{Flags: 1, Left: 32, Width: 800, Height: 600}}, ErrMonitorPrimaryPosition},
		{"top", []disp.MonitorLayout{{Flags: 1, Top: -32, Width: 800, Height: 600}}, ErrMonitorPrimaryPosition},
		{"count", many, errMonitorLayout},
		{"width", []disp.MonitorLayout{primary, {Left: 31999, Width: 768, Height: 600}}, errMonitorLayout},
		{"height", []disp.MonitorLayout{primary, {Top: -32167, Width: 768, Height: 600}}, errMonitorLayout},
	} {
		for _, channel := range []string{"absent", "waiting"} {
			t.Run(tc.name+"/"+channel, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					dials := 0
					c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
						dials++
						return nil, io.EOF
					})
					defer c.Close()
					c.OnDisconnect(func(error) {})
					c.connectedAt = time.Now()
					var sent []uint32
					control := disp.NewHandler(func(data []byte) error {
						sent = append(sent, binary.LittleEndian.Uint32(data[28:]))
						return nil
					}, discardLogger)
					control.OnReady(func() { c.flushPendingResize(control) })
					if channel == "waiting" {
						storeHandler(c, &c.dispHandler, control)
					}
					if err := c.Resize(640, 480); err != nil {
						t.Fatal(err)
					}
					timer := c.resizeTimer
					err := c.ResizeMulti(tc.layout)
					synctest.Wait()
					if !errors.Is(err, tc.want) || c.pendingResize.width != 640 || c.resizeTimer != timer || dials != 0 {
						t.Fatalf("rejected layout: %v, pending width %d, dials %d", err, c.pendingResize.width, dials)
					}
					storeHandler(c, &c.dispHandler, control)
					control.ProcessPDU(displayCaps())
					if !slices.Equal(sent, []uint32{640}) {
						t.Fatalf("flushed widths %v", sent)
					}
					checkResizeHandshake(t, c, 640, 480, nil)
					if err := c.Resize(900, 600); err != nil || !slices.Equal(sent, []uint32{640, 900}) {
						t.Fatalf("valid replacement: %v, widths %v", err, sent)
					}
					checkResizeHandshake(t, c, 900, 600, nil)
				})
			})
		}
	}
}

// TestResizeReconnectBoundary fits 16 monitors across exactly 32766
// pixels, including one left of the primary and one rounded down.
func TestResizeReconnectBoundary(t *testing.T) {
	c, _ := connectedClient(t)
	sent := readyDisp(c)
	layout := make([]disp.MonitorLayout, 16)
	want := make([]rdptest.Monitor, 16)
	for i := range layout {
		x := (i - 1) * 2048
		layout[i] = disp.MonitorLayout{Left: int32(x), Width: 2048, Height: 600}
		want[i] = rdptest.Monitor{X: x, Width: 2048, Height: 600, Primary: i == 1}
	}
	layout[1].Flags = disp.MonitorLayoutPrimary
	layout[15].Width, want[15].Width = 2047, 2046
	if err := c.ResizeMulti(layout); err != nil || len(*sent) != 1 {
		t.Fatalf("layout at limits: %v, writes %d", err, len(*sent))
	}
	checkResizeHandshake(t, c, 32766, 600, want)
}

// TestResizeLossDuringOffer loses the session either before any offer
// or after the offer ruled out the queued size but before the ready
// callback could run. Only the former needs to try the size on reconnect.
func TestResizeLossDuringOffer(t *testing.T) {
	for _, offer := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := reconnectClient(t, nil)
			defer c.Close()
			c.opts.Width, c.opts.Height = 640, 480
			lost := 0
			c.OnReconnecting(func() {
				lost++
				if offer {
					checkResizeHandshake(t, c, 640, 480, nil)
				} else {
					checkResizeHandshake(t, c, 900, 600, nil)
				}
				c.Close()
			})
			hook := &logHook{Handler: slog.DiscardHandler, message: "server caps", fn: func() {
				c.handleDisconnect(io.EOF)
			}}
			control := disp.NewHandler(func([]byte) error {
				t.Error("sent a layout after disconnect")
				return nil
			}, slog.New(hook))
			storeHandler(c, &c.dispHandler, control)
			control.OnReady(func() { c.flushPendingResize(control) })
			if err := c.Resize(900, 600); err != nil || c.pendingResize.width != 900 {
				t.Fatalf("queued resize: %v, width %d", err, c.pendingResize.width)
			}
			if offer {
				caps := displayCaps()
				binary.LittleEndian.PutUint32(caps[8:], 1)
				binary.LittleEndian.PutUint32(caps[12:], 800)
				binary.LittleEndian.PutUint32(caps[16:], 600)
				control.ProcessPDU(caps)
			} else {
				c.handleDisconnect(io.EOF)
			}
			synctest.Wait()
			if lost != 1 {
				t.Fatalf("reconnect notifications %d", lost)
			}
		})
	}
}

// checkResizeHandshake checks both the core dimensions and the monitor
// block prepared for a replacement connection.
func checkResizeHandshake(t *testing.T, c *Client, width, height uint16, want []rdptest.Monitor) {
	t.Helper()
	data, w, h, err := c.connectInitial(c.staticChannels())
	if err != nil {
		t.Fatal(err)
	}
	got := rdptest.ClientMonitors(data)
	if w != width || h != height || !slices.Equal(got, want) {
		t.Errorf("Connect Initial %dx%d %+v, want %dx%d %+v", w, h, got, width, height, want)
	}
}

// TestResizeRejected checks both immediate and deferred errors after
// the server has already received a usable two-monitor layout.
func TestResizeRejected(t *testing.T) {
	for _, mode := range []string{"direct", "queued"} {
		for _, failure := range []string{"count", "area", "write"} {
			t.Run(mode+"/"+failure, func(t *testing.T) {
				c, _ := connectedClient(t)
				sent := readyDisp(c)
				layout := []disp.MonitorLayout{
					{Flags: disp.MonitorLayoutPrimary, Width: 640, Height: 480},
					{Left: 640, Width: 640, Height: 480},
				}
				if err := c.ResizeMulti(layout); err != nil || len(*sent) != 1 {
					t.Fatalf("initial layout: %v, writes %d", err, len(*sent))
				}
				pair := []rdptest.Monitor{
					{Width: 640, Height: 480, Primary: true}, {X: 640, Width: 640, Height: 480},
				}
				checkResizeHandshake(t, c, 1280, 480, pair)
				var failures []error
				c.OnResizeError(func(err error) {
					failures = append(failures, err)
					if !c.resizeMu.TryLock() {
						t.Error("resize callback cannot submit another request")
						return
					}
					c.resizeMu.Unlock()
				})
				var widths []uint32
				control := disp.NewHandler(func(data []byte) error {
					w := binary.LittleEndian.Uint32(data[28:])
					if failure == "write" && w == 900 {
						return io.ErrClosedPipe
					}
					widths = append(widths, w)
					return nil
				}, discardLogger)
				storeHandler(c, &c.dispHandler, control)
				control.OnReady(func() { c.flushPendingResize(control) })
				caps := displayCaps()
				binary.LittleEndian.PutUint32(caps[8:], 1)
				binary.LittleEndian.PutUint32(caps[12:], 800)
				binary.LittleEndian.PutUint32(caps[16:], 600)
				if failure != "area" {
					binary.LittleEndian.PutUint32(caps[12:], 1920)
				}
				if mode == "direct" {
					control.ProcessPDU(caps)
				}
				var err error
				if failure == "count" {
					layout[0].Width = 800
					layout[1].Left = 800
					err = c.ResizeMulti(layout)
				} else {
					err = c.Resize(900, 600)
				}
				if mode == "queued" {
					if err != nil || !c.pendingResize.pending() {
						t.Fatalf("expected a queued resize, got %v", err)
					}
					checkResizeHandshake(t, c, 1280, 480, pair)
					control.ProcessPDU(caps)
					if len(failures) != 1 {
						t.Fatalf("deferred errors %v, want one", failures)
					}
					err = failures[0]
				} else if len(failures) != 0 {
					t.Errorf("direct request also reported deferred errors %v", failures)
				}
				if err == nil || failure == "write" && !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("unexpected %s error: %v", failure, err)
				}
				if len(widths) != 0 || c.pendingResize.pending() {
					t.Errorf("sent widths %v, pending %t", widths, c.pendingResize.pending())
				}
				checkResizeHandshake(t, c, 1280, 480, pair)
				if err := c.Resize(800, 600); err != nil || !slices.Equal(widths, []uint32{800}) {
					t.Fatalf("valid replacement: %v, widths %v", err, widths)
				}
				checkResizeHandshake(t, c, 800, 600, nil)
			})
		}
	}
}
