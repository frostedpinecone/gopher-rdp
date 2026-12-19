package rdp

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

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
