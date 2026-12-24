package rdp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// TestMonitorRedial negotiates on successive transports without a session
// reset, as happens during setup retries. Each peer stops after X.224.
func TestMonitorRedial(t *testing.T) {
	layout := []MonitorConfig{
		{Primary: true, Width: 1024, Height: 768},
		{X: -800, Width: 800, Height: 600},
	}
	c, err := NewClient(&Options{Host: "example.invalid", Monitors: layout})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	reply := func(flags byte) []byte {
		p := rdptest.Confirm(x224.ProtocolRDP, true)
		p[12] = flags // RDP_NEG_RSP flags
		return p
	}
	plain := []byte{3, 0, 0, 11, 6, x224.TypeConnectionConfirm, 0, 0, 0, 0, 0}
	for _, tc := range []struct {
		name   string
		reply  []byte
		count  int
		refuse bool
	}{
		{"advertised", reply(0x01), 2, false},
		{"withdrawn", reply(0), 2, true},
		{"graphics only", reply(0x02), 2, true},
		{"combined flags", reply(0x03), 2, false},
		{"no record", plain, 2, true},
		{"one monitor", reply(0), 1, false},
		{"ordinary desktop", plain, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()
			conn := &packetCapture{Conn: raw}
			conn.input.Reset(tc.reply)
			c.dialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }
			c.opts.Monitors = layout[:tc.count]
			err := c.connect()
			if !errors.Is(err, ErrMCSConnectFailed) || conn.input.Len() != 0 || len(conn.packets) == 0 {
				t.Fatalf("setup: %v, unread bytes %d, writes %d", err, conn.input.Len(), len(conn.packets))
			}
			if tc.refuse {
				if !errors.Is(err, ErrNotSupported) || len(conn.packets) != 1 {
					t.Errorf("got %v and %d writes, want unsupported layout after X.224 alone", err, len(conn.packets))
				}
				return
			}
			if !errors.Is(err, io.EOF) || len(conn.packets) != 2 || !bytes.Contains(conn.packets[1], []byte("Duca")) {
				t.Fatalf("expected Connect Initial and EOF, got %d writes and %v", len(conn.packets), err)
			}
			got := rdptest.ClientMonitors(conn.packets[1])
			if tc.count == 2 {
				if len(got) != 2 || !got[0].Primary || got[1].X != -800 {
					t.Errorf("advertised layout: %+v", got)
				}
			} else if len(got) != 0 {
				t.Errorf("unexpected monitor block: %+v", got)
			}
		})
	}
}

// TestReconnectMonitorRefusal stops recovery when the replacement
// server cannot accept the saved layout, even with retries left.
func TestReconnectMonitorRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, peer := net.Pipe()
		defer peer.Close()
		conn := &packetCapture{Conn: raw}
		conn.input.Reset(rdptest.Confirm(x224.ProtocolRDP, true))
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials > 1 {
				return nil, io.EOF
			}
			return conn, nil
		})
		defer c.Close()
		c.opts.MaxReconnectAttempts = 2
		c.opts.Monitors = []MonitorConfig{
			{Primary: true, Width: 800, Height: 600},
			{X: 800, Width: 800, Height: 600},
		}
		var reported []error
		c.OnDisconnect(func(err error) { reported = append(reported, err) })
		c.handleDisconnect(io.EOF)
		err := checkRefusal(t, c, &reported, ErrNotSupported)
		if !errors.Is(err, ErrMCSConnectFailed) || dials != 1 || len(conn.packets) != 1 {
			t.Errorf("got %v, %d dials and %d writes, want one X.224 request", err, dials, len(conn.packets))
		}
	})
}

// TestInitialMonitorLimits checks public options and the last check
// before the MCS write independently. A capture peer returns EOF only
// after recording a valid Connect Initial.
func TestInitialMonitorLimits(t *testing.T) {
	pair := func(x, y, w, h int) []MonitorConfig {
		return []MonitorConfig{
			{X: x, Y: y, Width: w, Height: h},
			{Primary: true, Width: w, Height: h},
		}
	}
	row := func(count, width int) []MonitorConfig {
		layout := make([]MonitorConfig, count)
		for i := range layout {
			layout[i] = MonitorConfig{Primary: i == 0, X: i * width, Width: width, Height: 600}
		}
		return layout
	}
	for _, tc := range []struct {
		name          string
		layout        []MonitorConfig
		width, height uint16 // zero for rejection
	}{
		{"sixteen", row(16, 800), 12800, 600},
		{"seventeen", row(17, 800), 0, 0},
		{"four wide", row(4, 8192), 0, 0},
		{"minimum", pair(-100, 0, 100, 200), 200, 200},
		{"too narrow", pair(0, -200, 198, 200), 0, 0},
		{"too short", pair(-200, 0, 200, 199), 0, 0},
		{"maximum width", []MonitorConfig{
			{X: -16384, Width: 16384, Height: 200}, {Primary: true, Width: 16383, Height: 200},
		}, 32766, 200},
		{"too wide", pair(-16385, 0, 16382, 200), 0, 0},
		{"maximum height", pair(0, -16383, 200, 16383), 200, 32766},
		{"too tall", pair(0, -16384, 200, 16383), 0, 0},
		{"overflow x", pair(math.MaxInt, 0, 200, 200), 0, 0},
		{"overflow y", pair(0, math.MinInt, 200, 200), 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Host: "example.invalid", Monitors: slices.Clone(tc.layout)}
			err := opts.Validate()
			c, conn := captureClient()
			c.opts.Monitors = tc.layout
			setup := c.mcsConnect()
			if tc.width == 0 {
				if !errors.Is(err, errMonitorLayout) {
					t.Errorf("Validate accepted an invalid layout or returned the wrong error: %v", err)
				}
				if !errors.Is(setup, ErrMCSConnectFailed) || !errors.Is(setup, errMonitorLayout) || len(conn.packets) != 0 {
					t.Errorf("MCS wrote %d packets, error %v", len(conn.packets), setup)
				}
				return
			}
			if err != nil || !errors.Is(setup, io.EOF) || len(conn.packets) != 1 {
				t.Fatalf("Validate %v, MCS %v, writes %d", err, setup, len(conn.packets))
			}
			got := rdptest.ClientMonitors(conn.packets[0])
			if c.opts.Width != tc.width || c.opts.Height != tc.height || len(got) != len(tc.layout) {
				t.Fatalf("sent %dx%d with %d monitors, want %dx%d with %d", c.opts.Width, c.opts.Height, len(got), tc.width, tc.height, len(tc.layout))
			}
			for i, m := range tc.layout {
				want := rdptest.Monitor{X: m.X, Y: m.Y, Width: m.Width &^ 1, Height: m.Height, Primary: m.Primary}
				if got[i] != want {
					t.Errorf("monitor %d: %+v, want %+v", i, got[i], want)
				}
			}
		})
	}
}

// TestInitialMonitorReconnect checks that a connection loss keeps
// all 16 initial monitors, including a primary other than the first.
func TestInitialMonitorReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) { return conn, nil })
		defer c.Close()
		c.OnDisconnect(func(error) {})
		c.opts.MaxReconnectAttempts = 1
		want := make([]rdptest.Monitor, 16)
		for i := range want {
			x := (i - 15) * 800
			c.opts.Monitors = append(c.opts.Monitors, MonitorConfig{X: x, Width: 800, Height: 600, Primary: i == 15})
			want[i] = rdptest.Monitor{X: x, Width: 800, Height: 600, Primary: i == 15}
		}
		if err := c.opts.Validate(); err != nil {
			t.Fatal(err)
		}
		checkResizeHandshake(t, c, 12800, 600, want)
		c.handleDisconnect(io.EOF)
		got := rdptest.ClientMonitors(replacementConnectInitial(t, peer))
		if !slices.Equal(got, want) {
			t.Errorf("replacement announced %+v, want %+v", got, want)
		}
	})
}

// replacementConnectInitial answers a new connection's X.224 request
// and TLS handshake on peer, and returns the Connect Initial it sends.
func replacementConnectInitial(t *testing.T, peer net.Conn) []byte {
	t.Helper()
	if err := peer.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := rdptest.ReadTPKT(peer); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write(rdptest.ConfirmTLS()); err != nil {
		t.Fatal(err)
	}
	server := tls.Server(peer, &tls.Config{Certificates: []tls.Certificate{rdptest.Certificate(t)}, MinVersion: tls.VersionTLS12})
	data, err := rdptest.ReadTPKT(server)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestReconnectKeepsMonitorLayout changes a two-monitor layout and
// checks the monitors the next connection announces: after a lost
// connection when the display channel carried the change, and at once
// when the server has no display channel. The caller then reuses its
// slice, which must change nothing.
func TestReconnectKeepsMonitorLayout(t *testing.T) {
	for _, channel := range []bool{true, false} {
		name := "display channel"
		if !channel {
			name = "no display channel"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, oldPeer := net.Pipe()
				defer oldPeer.Close()
				conn, peer := net.Pipe()
				defer peer.Close()
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) { return conn, nil })
				defer c.Close()
				c.OnDisconnect(func(error) {})
				c.conn = old
				c.opts.MaxReconnectAttempts = 1
				c.opts.Monitors = []MonitorConfig{{Width: 1024, Height: 768, Primary: true}, {X: 1024, Width: 800, Height: 600}}
				c.opts.Width, c.opts.Height = 1824, 768
				var sent *[][]byte
				if channel {
					sent = readyDisp(c)
				}
				// Connection setup also rounds odd widths down. Only
				// display control raises a short side to 200 pixels.
				layout := []disp.MonitorLayout{
					{Flags: disp.MonitorLayoutPrimary, Width: 1920, Height: 1080},
					{Left: -1280, Top: -100, Width: 1281, Height: 180},
				}
				if err := c.ResizeMulti(layout); err != nil {
					t.Fatal(err)
				}
				layout[0].Flags, layout[1].Width = 0, 640
				if channel {
					if len(*sent) != 1 {
						t.Fatalf("sent %d layouts on the display channel, want 1", len(*sent))
					}
					c.handleDisconnect(io.EOF)
				}
				got := rdptest.ClientMonitors(replacementConnectInitial(t, peer))
				want := []rdptest.Monitor{
					{Width: 1920, Height: 1080, Primary: true}, {X: -1280, Y: -100, Width: 1280, Height: 200},
				}
				if !slices.Equal(got, want) {
					t.Errorf("replacement announced %+v, want %+v", got, want)
				}
			})
		})
	}
}
