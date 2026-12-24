package web

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// lateRow is the row that these tests draw in.
const lateRow = 7

// red is the colour of [rdptest.Frame]'s pixel for a first byte of 0,
// 5 red bits and 2 of the green ones in little-endian RGB565.
var red = []byte{0x7b, 0xe3, 0, 0xff}

// TestLateTab draws a pixel before a tab opens. The tab starts with the
// client's picture of its part of the desktop, which has the pixel, though
// this server ignores requests to redraw. The next update follows.
func TestLateTab(t *testing.T) {
	const x, y = 200, lateRow
	t.Run("one monitor", func(t *testing.T) {
		srv := rdptest.Listen(t)
		client, session := connectAndDraw(t, srv, rdptest.Frame(x, y, 0))
		viewer := httptest.NewServer(NewWebHandler(client, nil, 320, 240, rdp.KeyboardScancode))
		t.Cleanup(viewer.Close)
		// The second tab takes the session over.
		for _, tab := range []string{"first tab", "second tab"} {
			conn := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240")
			t.Cleanup(func() { _ = conn.Close() })
			checkFirstPicture(t, conn, tab, 320, 240, x)
		}
		conn := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240")
		t.Cleanup(func() { _ = conn.Close() })
		checkFirstPicture(t, conn, "third tab", 320, 240, x)
		writeServer(t, session.TLS, rdptest.Frame(9, 8, 1))
		if gotX, gotY := nextBitmapAt(t, conn); gotX != 9 || gotY != 8 {
			t.Errorf("the next update is at (%d, %d), want (9, 8)", gotX, gotY)
		}
	})
	t.Run("two monitors", func(t *testing.T) {
		srv := rdptest.Listen(t)
		v := openMonitors(t, srv)
		tab0 := v.attach(t, 0, 320, 240)
		tabReady(t, srv.Next(t, 10*time.Second))
		tab1 := v.attach(t, 1, 400, 300) // changes the layout, which reconnects
		session := srv.Next(t, 10*time.Second)
		tabReady(t, session)
		waitConnected(t, tab0)
		waitConnected(t, tab1)
		writeServer(t, session.TLS, rdptest.Frame(320+x, y, 0))
		if gotX, _ := nextBitmapAt(t, tab1); gotX != x {
			t.Fatalf("the pixel is at column %d of the second tab, want %d", gotX, x)
		}
		again := v.attach(t, 1, 400, 300)
		checkFirstPicture(t, again, "reopened second tab", 400, 300, x)
		if err := sendClientFrame(again, wsBinary, []byte{inputRedraw}); err != nil {
			t.Fatal(err)
		}
		checkFirstPicture(t, again, "tab that lost its picture", 400, 300, x)
	})
}

// connectAndDraw connects a client to srv and waits until it has drawn a
// frame.
func connectAndDraw(t *testing.T, srv *rdptest.Server, frame []byte) (*rdp.Client, *rdptest.Session) {
	t.Helper()
	opts := recoveryOptions(srv)
	opts.Width, opts.Height = 320, 240
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	drawn := make(chan struct{}, 1)
	client.OnBitmap(func(*rdp.BitmapUpdate) {
		select {
		case drawn <- struct{}{}:
		default:
		}
	})
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	session := srv.Next(t, 10*time.Second)
	writeServer(t, session.TLS, frame)
	select {
	case <-drawn:
	case <-time.After(10 * time.Second):
		t.Fatal("the client drew nothing")
	}
	return client, session
}

// checkFirstPicture checks that a tab first draws a whole w×h desktop with
// a red pixel in column x of lateRow.
func checkFirstPicture(t *testing.T, tab net.Conn, name string, w, h, x int) {
	t.Helper()
	gotX, gotY, gotW, gotH, pixels := nextBitmap(t, tab)
	if gotX != 0 || gotY != 0 || gotW != w || gotH != h {
		t.Fatalf("%s starts with a bitmap of %dx%d at (%d, %d), want the %dx%d desktop", name, gotW, gotH, gotX, gotY, w, h)
	}
	if got := pixels[(lateRow*w+x)*4:][:4]; !slices.Equal(got, red) {
		t.Errorf("%s starts with % x at the drawn pixel, want % x", name, got, red)
	}
	if got := pixels[:3]; !slices.Equal(got, []byte{0, 0, 0}) {
		t.Errorf("%s starts with % x in the corner, want black", name, got)
	}
}

// graphicsServer is a server's side of the graphics channel, on dynamic
// channel 7. It ignores requests to redraw, as KRDP 6.8.4 does.
type graphicsServer struct {
	t       *testing.T
	s       *rdptest.Session
	drdynvc uint16
}

// openGraphics opens the graphics channel of a session.
func openGraphics(t *testing.T, s *rdptest.Session) *graphicsServer {
	t.Helper()
	network := bytes.Index(s.ConnectInitial, []byte{0x03, 0xc0}) // CS_NET, whose channels follow 8 bytes later
	channel := bytes.Index(s.ConnectInitial, []byte("drdynvc"))
	if network < 0 || channel < network+8 {
		t.Fatal("the client asked for no dynamic channels")
	}
	g := &graphicsServer{t, s, uint16(1004 + (channel-network-8)/12)}
	g.write(append([]byte{0x10, 7}, "Microsoft::Windows::RDS::Graphics\x00"...))
	return g
}

// write sends a dynamic channel PDU.
func (g *graphicsServer) write(pdu []byte) {
	g.t.Helper()
	chunk := binary.LittleEndian.AppendUint32(nil, uint32(len(pdu)))
	writeServer(g.t, g.s.TLS, rdptest.SendData(g.drdynvc, append(append(chunk, 3, 0, 0, 0), pdu...)))
}

// send sends a graphics command without compression.
func (g *graphicsServer) send(cmd uint16, body ...byte) {
	g.t.Helper()
	pdu := binary.LittleEndian.AppendUint16([]byte{0x30, 7, 0xe0, 4}, cmd)
	pdu = binary.LittleEndian.AppendUint32(append(pdu, 0, 0), uint32(8+len(body)))
	g.write(append(pdu, body...))
}

// confirm answers an offer with version 10.7.
func (g *graphicsServer) confirm() {
	g.t.Helper()
	g.send(egfx.CmdCapsConfirm, append(binary.LittleEndian.AppendUint32(nil, egfx.CapVersion107), 4, 0, 0, 0, 0, 0, 0, 0)...)
}

// draw sends a frame with a surface of 320×240 pixels and one update of 2×2
// pixels at (x, 7): red ones, or an H.264 picture whose NAL unit starts with
// unit.
func (g *graphicsServer) draw(x byte, codec uint16, unit byte) {
	g.t.Helper()
	g.send(egfx.CmdStartFrame, make([]byte, 8)...)
	g.send(egfx.CmdCreateSurface, 1, 0, 0x40, 1, 240, 0, egfx.PixelFormatXRGB8888)
	g.send(egfx.CmdMapSurfaceToOutput, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	g.update(x, codec, unit)
	g.send(egfx.CmdEndFrame, make([]byte, 4)...)
}

// update sends the update of a frame that draw describes.
func (g *graphicsServer) update(x byte, codec uint16, unit byte) {
	g.t.Helper()
	data := bytes.Repeat([]byte{0, 0xe3, 0x7b, 0}, 4) // blue, green, red
	if codec == egfx.CodecAVC420 {
		data = []byte{1, 0, 0, 0, x, 0, 7, 0, x + 2, 0, 9, 0, 22, 100, 0, 0, 1, unit}
	}
	g.send(egfx.CmdWireToSurface1, append([]byte{1, 0, byte(codec), 0, egfx.PixelFormatXRGB8888,
		x, 0, 7, 0, x + 2, 0, 9, 0, byte(len(data)), 0, 0, 0}, data...)...)
}

// expect reads what the client sends until it has seen the wanted steps:
// an offer with or without H.264, or a request to redraw.
func (g *graphicsServer) expect(when string, want ...string) {
	g.t.Helper()
	if err := g.s.Raw.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		g.t.Fatal(err)
	}
	var got []string
	for len(got) < len(want) {
		packet, err := rdptest.ReadTPKT(g.s.TLS)
		if err != nil {
			g.t.Fatalf("%s: the client sent %q, want %q: %v", when, got, want, err)
		}
		if kind, _, ok := shareData(packet); ok && kind == 33 {
			got = append(got, "redraw")
		}
		// The offer starts with its sets for 10.7, whose flags follow.
		offer := append(binary.LittleEndian.AppendUint32(nil, egfx.CapVersion107), 4, 0, 0, 0)
		if i := bytes.Index(packet, offer); i >= 0 && binary.LittleEndian.Uint32(packet[i+8:])&egfx.CapsFlagAVCDisabled == 0 {
			got = append(got, "H.264")
		} else if i >= 0 {
			got = append(got, "no H.264")
		}
	}
	if !slices.Equal(got, want) {
		g.t.Fatalf("%s: the client sent %q, want %q", when, got, want)
	}
}

// TestLateTabH264 connects before any tab opens, so without H.264, and
// opens tabs that take it or not. Each starts with the whole picture, here
// from a server that sends it again only after another H.264 choice.
func TestLateTabH264(t *testing.T) {
	srv := rdptest.Listen(t)
	opts := recoveryOptions(srv)
	opts.Width, opts.Height, opts.GFX = 320, 240, true
	client, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	drawn := make(chan struct{}, 1)
	client.OnStridedBitmap(func(int, int, int, int, []byte, int) { drawn <- struct{}{} })
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	g := openGraphics(t, srv.Next(t, 10*time.Second))
	g.expect("before a tab", "no H.264")
	g.confirm()
	g.draw(200, egfx.CodecUncompressed, 0)
	<-drawn

	viewer := httptest.NewServer(NewWebHandler(client, nil, 320, 240, rdp.KeyboardScancode))
	t.Cleanup(viewer.Close)
	open := func(h264 string) net.Conn {
		tab := dialWebSocket(t, viewer.URL, "/ws?w=320&h=240"+h264)
		t.Cleanup(func() { _ = tab.Close() })
		return tab
	}
	skipTo := func(tab net.Conn, column int) { // past the picture that it starts with
		for x := -1; x != column; {
			x, _, _, _, _ = nextBitmap(t, tab)
		}
	}
	expectVideo := func(tab net.Conn, x byte) {
		t.Helper()
		g.draw(x, egfx.CodecAVC420, 0x65)
		if msg := nextMessage(t, tab, wsMsgH264); msg[4] != x {
			t.Errorf("the tab got H.264 for column %d, want %d", msg[4], x)
		}
	}

	first := open("&avc=1")
	checkFirstPicture(t, first, "first tab", 320, 240, 200)
	g.expect("first tab with H.264", "H.264", "redraw")
	g.confirm()
	expectVideo(first, 10)

	second := open("&avc=1")
	g.expect("second tab with H.264", "no H.264", "redraw")
	g.confirm()
	g.draw(15, egfx.CodecUncompressed, 0)
	g.expect("second tab, after a frame without H.264", "H.264")
	g.confirm()
	expectVideo(second, 20)

	open("&avc=1")
	g.expect("third tab with H.264", "no H.264", "redraw")
	g.confirm()
	g.draw(25, egfx.CodecUncompressed, 0)
	g.expect("third tab, after a frame without H.264", "H.264")
	g.confirm()
	g.draw(26, egfx.CodecAVC420, 0x61) // goes on without a key picture
	g.expect("third tab, which cannot join", "no H.264")
	g.confirm()

	third := open("")
	g.expect("tab without H.264", "redraw")
	g.draw(30, egfx.CodecUncompressed, 0)
	skipTo(third, 30)
	// Its page finds only now that it decodes H.264, and says so twice.
	for range 2 {
		if err := sendClientFrame(third, wsBinary, []byte{inputH264}); err != nil {
			t.Fatal(err)
		}
	}
	g.expect("late H.264", "H.264")
	g.confirm()
	expectVideo(third, 35)

	fourth := open("")
	g.expect("tab without H.264 again", "no H.264", "redraw")
	g.confirm()
	g.draw(40, egfx.CodecUncompressed, 0)
	skipTo(fourth, 40)
	last := open("&avc=1")
	checkFirstPicture(t, last, "last tab", 320, 240, 40)
	g.expect("last tab with H.264", "H.264", "redraw")
	g.confirm()
	expectVideo(last, 50)
	// It loses its picture. The client's lacks the H.264 at column 50.
	if err := sendClientFrame(last, wsBinary, []byte{inputRedraw}); err != nil {
		t.Fatal(err)
	}
	checkFirstPicture(t, last, "tab that lost its picture", 320, 240, 40)
	g.expect("tab that lost its picture", "no H.264", "redraw")
}
