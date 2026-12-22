package rdp

import (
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
	if _, err := peer.Write(rdptest.Confirm(x224.ProtocolSSL, true)); err != nil {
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
				layout := []disp.MonitorLayout{
					{Flags: disp.MonitorLayoutPrimary, Width: 1920, Height: 1080},
					{Left: -1280, Top: -100, Width: 1281, Height: 1024},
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
					{Width: 1920, Height: 1080, Primary: true}, {X: -1280, Y: -100, Width: 1280, Height: 1024},
				}
				if !slices.Equal(got, want) {
					t.Errorf("replacement announced %+v, want %+v", got, want)
				}
			})
		})
	}
}
