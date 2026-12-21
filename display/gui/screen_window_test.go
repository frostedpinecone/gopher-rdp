//go:build gui

package gui

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/hajimehoshi/ebiten/v2"
)

// windowScreenEnv makes the test binary run TestSessionScreenWindow's
// checks itself, in a process of their own: Ebitengine runs one game a
// process.
const windowScreenEnv = "GOPHER_RDP_WINDOW_TEST_SCREEN"

// screenSamples keeps what the viewer's Draw showed at each step, and
// reads the pixels once Ebitengine runs, as ReadPixels requires.
type screenSamples struct {
	names  []string
	images []*ebiten.Image
	pixels [][4]byte
}

// capture draws the viewer's top-left pixel into a new image.
func (s *screenSamples) capture(name string, g *game) {
	img := ebiten.NewImage(1, 1)
	g.Draw(img)
	s.names = append(s.names, name)
	s.images = append(s.images, img)
}

// Layout returns a fixed size; the samples draw nothing.
func (s *screenSamples) Layout(_, _ int) (int, int) { return windowW, windowH }

// Draw draws nothing.
func (s *screenSamples) Draw(*ebiten.Image) {}

// Update reads every captured pixel and ends the game.
func (s *screenSamples) Update() error {
	for _, img := range s.images {
		var pixel [4]byte
		img.ReadPixels(pixel[:])
		s.pixels = append(s.pixels, pixel)
	}
	return ebiten.Termination
}

// screenSend writes packets and a default pointer update on the
// session, and waits for the pointer update to arrive, so the client has
// handled the packets before it.
func screenSend(t *testing.T, c *rdp.Client, peer *rdptest.Session, packets ...[]byte) {
	t.Helper()
	done := make(chan struct{})
	c.OnPointer(func(p *rdp.PointerUpdate) {
		if p.Type == rdp.PointerDefault {
			close(done)
		}
	})
	marker := rdptest.ShareData(pdu.PDUType2Pointer, 0, []byte{1, 0, 0, 0, 0, 0x7f, 0, 0})
	for _, packet := range append(packets, marker) {
		if _, err := peer.TLS.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-done:
	case <-time.After(msgTimeout):
		t.Fatal("the pointer update after the packets did not arrive")
	}
}

// screenFrame is a slow-path bitmap update of one 16 bpp pixel at the
// top left, lo and hi being its two bytes.
func screenFrame(lo, hi byte) []byte {
	return rdptest.ShareData(pdu.PDUType2Update, 0, rdptest.BitmapPayload(0, 0, []byte{lo, hi, 0, 0}))
}

// screenDVC wraps a dynamic channel message on drdynvc, the second
// static channel, after rdpdr.
func screenDVC(p []byte) []byte {
	header := binary.LittleEndian.AppendUint32(nil, uint32(len(p)))
	header = binary.LittleEndian.AppendUint32(header, 3)
	return rdptest.SendData(rdptest.FirstChannel+1, append(header, p...))
}

// screenBlueSurface opens the graphics channel as channel 8, then
// creates a one-pixel surface, maps it to the top left and fills it
// blue, and closes the channel again.
func screenBlueSurface() [][]byte {
	open := screenDVC(append(append([]byte{0x10, 8}, egfx.ChannelName...), 0))
	fill := screenDVC([]byte{0x30, 8, 0xe0, 4,
		9, 0, 0, 0, 15, 0, 0, 0, 1, 0, 1, 0, 1, 0, 0x20,
		15, 0, 0, 0, 20, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		4, 0, 0, 0, 24, 0, 0, 0, 1, 0, 255, 0, 0, 255, 1, 0,
		0, 0, 0, 0, 1, 0, 1, 0})
	return [][]byte{open, fill, screenDVC([]byte{0x40, 8})}
}

// awaitReconnect runs start and waits for the session to reconnect and
// run viewer, the viewer's own reconnected callback.
func awaitReconnect(t *testing.T, c *rdp.Client, viewer func(), start func() error) {
	t.Helper()
	ready := make(chan struct{})
	c.OnReconnected(func() {
		viewer()
		close(ready)
	})
	if err := start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(msgTimeout):
		t.Fatal("the session did not reconnect")
	}
}

// TestSessionScreenWindow checks what the viewer shows when it attaches
// after the session drew, after a reactivation the server draws during,
// and after reconnects at the same and at another size before anything
// is drawn: each time the current connection's framebuffer, without the
// server drawing again. It runs only through scripts/gui-window-test.sh.
func TestSessionScreenWindow(t *testing.T) {
	requireWindowTest(t)
	if os.Getenv(windowScreenEnv) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=25s")
		cmd.Env = append(os.Environ(), windowScreenEnv+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
			t.Fatalf("the screen checks returned %v:\n%s", err, out)
		}
		return
	}
	server := rdptest.Listen(t)
	opts := &rdp.Options{Host: "127.0.0.1", Port: server.Port(), Username: "test",
		Width: windowW, Height: windowH, NoDPR: true, GFX: true, AutoReconnect: true, MaxReconnectAttempts: 1}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	peer := server.Next(t, msgTimeout)
	var samples screenSamples
	want := map[string][4]byte{}
	step := func(name string, g *game, pixel [4]byte) {
		samples.capture(name, g)
		want[name] = pixel
	}
	red, green, blue, none := [4]byte{255, 0, 0, 255}, [4]byte{0, 255, 0, 255}, [4]byte{0, 0, 255, 255}, [4]byte{0, 0, 0, 255}

	screenSend(t, c, peer, screenBlueSurface()...)
	g := newGame(c, opts, windowW, windowH)
	viewer := c.GetOnReconnected()
	step("attached after the session drew", g, blue)
	screenSend(t, c, peer, screenFrame(224, 7))
	step("an ordinary update", g, green)

	rdptest.Reactivate(t, peer.TLS, screenFrame(0, 248))
	screenSend(t, c, peer)
	step("drawn during a reactivation", g, red)
	screenSend(t, c, peer, screenFrame(224, 7))
	step("an update before the connection drops", g, green)

	awaitReconnect(t, c, viewer, peer.Raw.Close)
	step("reconnected at the same size", g, none)
	peer = server.Next(t, msgTimeout)
	screenSend(t, c, peer, screenFrame(0, 248))
	step("drawn after reconnecting", g, red)

	awaitReconnect(t, c, viewer, func() error {
		return c.ResizeMulti([]disp.MonitorLayout{{Flags: 1, Width: 400, Height: 300}})
	})
	step("reconnected at another size", g, none)
	g.mu.Lock()
	w, h := g.width, g.height
	g.mu.Unlock()
	if w != 400 || h != 300 {
		t.Errorf("after reconnecting at 400x300 the viewer is %dx%d", w, h)
	}

	if err := runWindow(&samples, windowW, windowH, true, "screen"); err != nil {
		t.Fatal(err)
	}
	if len(samples.pixels) != len(samples.names) {
		t.Fatalf("read %d of %d pixels", len(samples.pixels), len(samples.names))
	}
	for i, name := range samples.names {
		if samples.pixels[i] != want[name] {
			t.Errorf("%s: the viewer showed %v, want %v", name, samples.pixels[i], want[name])
		}
	}
}
