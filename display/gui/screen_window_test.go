//go:build gui

package gui

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/hajimehoshi/ebiten/v2"
)

// windowScreenEnv names the screen test that the test binary runs in a
// process of its own: Ebitengine runs one game a process.
const windowScreenEnv = "GOPHER_RDP_WINDOW_TEST_SCREEN"

// screenSamples keeps what the viewer's Draw showed at each step and
// what it had to show, and reads the pixels once Ebitengine runs, as
// ReadPixels requires.
type screenSamples struct {
	names  []string
	want   [][]byte
	images []*ebiten.Image
	pixels [][]byte
}

// expect draws the left end of the viewer's top row into a new image as
// wide as want, the RGBA pixels the viewer must show there now.
func (s *screenSamples) expect(name string, g *game, want ...[4]byte) {
	img := ebiten.NewImage(len(want), 1)
	g.Draw(img)
	var pixels []byte
	for _, p := range want {
		pixels = append(pixels, p[:]...)
	}
	s.names = append(s.names, name)
	s.want = append(s.want, pixels)
	s.images = append(s.images, img)
}

// Layout returns a fixed size; the samples draw nothing.
func (s *screenSamples) Layout(_, _ int) (int, int) { return windowW, windowH }

// Draw draws nothing.
func (s *screenSamples) Draw(*ebiten.Image) {}

// snapshotWindow exercises both diagnostic shortcuts inside the game
// loop, where Ebitengine permits reading screen pixels.
type snapshotWindow struct {
	screenSamples
	viewer *game
	size   image.Point
}

// Update overlaps the two reads with replacement of the screen.
func (s *snapshotWindow) Update() error {
	g := s.viewer
	g.refreshScreenFromFramebuffer()
	s.size = g.screen.Bounds().Size()
	for _, read := range []func(){g.refreshScreenFromFramebuffer, g.dumpScreen} {
		var wg sync.WaitGroup
		wg.Go(func() { g.resized(400, 300) })
		read()
		wg.Wait()
	}
	return ebiten.Termination
}

// TestSnapshotWindow verifies a saved pixel and the new screen after
// resizing while the viewer reads its screen on the game thread.
func TestSnapshotWindow(t *testing.T) {
	if !inScreenProcess(t) {
		return
	}
	t.Chdir(t.TempDir())
	opts := &rdp.Options{GFX: true}
	c, _, peer := screenSession(t, opts)
	g := newGame(c, opts, windowW, windowH)
	// Deliver the new framebuffer before its resize notification.
	c.OnResize(nil)
	screenSend(t, c, peer, gfxOpen(), gfxMessage(gfxCommand(14, le16(400, 0, 300, 0, 0, 0))))
	if w, h := c.FramebufferDims(); w != 400 || h != 300 || g.screen.Bounds().Dx() != windowW {
		t.Fatalf("resize setup: framebuffer %dx%d, viewer %v", w, h, g.screen.Bounds())
	}
	screenSend(t, c, peer, gfxSurface(1), gfxFill(0, 1, 1, 2, 3))
	view := &snapshotWindow{viewer: g}
	if err := runWindow(view, windowW, windowH, true, "snapshot"); err != nil {
		t.Fatal(err)
	}
	if view.size != image.Pt(400, 300) {
		t.Errorf("refresh kept %v, want the new framebuffer size", view.size)
	}
	got, err := os.ReadFile("screen_400x300.ppm")
	const header = "P6\n400 300\n255\n"
	if err != nil || len(got) != len(header)+400*300*3 || !bytes.HasPrefix(got, []byte(header+"\x01\x02\x03")) {
		t.Fatalf("snapshot prefix %x, length %d, error %v", got[:min(20, len(got))], len(got), err)
	}
}

// Update reads every captured image and ends the game.
func (s *screenSamples) Update() error {
	for _, img := range s.images {
		pixels := make([]byte, 4*img.Bounds().Dx())
		img.ReadPixels(pixels)
		s.pixels = append(s.pixels, pixels)
	}
	return ebiten.Termination
}

// check runs the game that reads the pixels and reports each step whose
// pixels differ from those it expected.
func (s *screenSamples) check(t *testing.T) {
	t.Helper()
	if err := runWindow(s, windowW, windowH, true, "screen"); err != nil {
		t.Fatal(err)
	}
	if len(s.pixels) != len(s.names) {
		t.Fatalf("read %d of %d images", len(s.pixels), len(s.names))
	}
	for i, name := range s.names {
		if !bytes.Equal(s.pixels[i], s.want[i]) {
			t.Errorf("%s: the viewer showed %v, want %v", name, s.pixels[i], s.want[i])
		}
	}
}

// inScreenProcess reports whether this process runs t's checks. In the
// test run it starts the test binary again for t alone, with
// windowScreenEnv naming it, and fails unless that run passes.
func inScreenProcess(t *testing.T) bool {
	t.Helper()
	requireWindowTest(t)
	if os.Getenv(windowScreenEnv) == t.Name() {
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=25s")
	cmd.Env = append(os.Environ(), windowScreenEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("the screen checks returned %v:\n%s", err, out)
	}
	return false
}

// screenSession connects a client with opts to a 320×240 desktop on a
// loopback server, and returns it with the server and its first
// session.
func screenSession(t *testing.T, opts *rdp.Options) (*rdp.Client, *rdptest.Server, *rdptest.Session) {
	t.Helper()
	server := rdptest.Listen(t)
	opts.Host, opts.Port, opts.Username = "127.0.0.1", server.Port(), "test"
	opts.Width, opts.Height, opts.NoDPR = windowW, windowH, true
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	return c, server, server.Next(t, msgTimeout)
}

// screenMarkers counts the markers screenSend has sent, so that each is a
// cached pointer index of its own: a new OnPointer callback gets the
// current pointer at once, which is the marker before.
var screenMarkers atomic.Uint32

// screenSend writes packets and a marker, a cached pointer update the
// client has no shape for, and waits for the marker to arrive, so the
// client has handled the packets before it. It returns the types of the
// other pointer updates the packets made, leaving out cached ones.
func screenSend(t *testing.T, c *rdp.Client, peer *rdptest.Session, packets ...[]byte) []byte {
	t.Helper()
	index := uint16(1000 + screenMarkers.Add(1))
	done, seen := make(chan struct{}), make(chan byte, 16)
	c.OnPointer(func(p *rdp.PointerUpdate) {
		switch {
		case p.Type == rdp.PointerCached && p.CacheIndex == index:
			close(done)
		case p.Type != rdp.PointerCached:
			seen <- p.Type
		}
	})
	// Registering gave the current pointer at once; leave it out.
	for len(seen) > 0 {
		<-seen
	}
	marker := rdptest.ShareData(pdu.PDUType2Pointer, 0, slices.Concat(le16(7, 0), le16(index)))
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
	var types []byte
	for len(seen) > 0 {
		types = append(types, <-seen)
	}
	return types
}

// screenBitmaps builds a slow-path bitmap update with a one-pixel
// rectangle at each x on the top row, of the 16 bpp colour lo and hi.
func screenBitmaps(lo, hi byte, xs ...uint16) []byte {
	pixels := make([]screenPixel, len(xs))
	for i, x := range xs {
		pixels[i] = screenPixel{x, lo, hi}
	}
	return screenPixels(pixels...)
}

// screenPixel is a one-pixel rectangle at x on the top row and its 16
// bpp colour.
type screenPixel struct {
	x      uint16
	lo, hi byte
}

// screenPixels builds a slow-path bitmap update that draws the pixels
// in order, as one batch.
func screenPixels(pixels ...screenPixel) []byte {
	payload := le16(1, uint16(len(pixels))) // UPDATETYPE_BITMAP and the rectangle count
	for _, p := range pixels {
		// destLeft, destTop, destRight, destBottom, a width of two (the
		// row's second pixel is padding), height, bitsPerPixel, flags
		// and bitmapLength.
		payload = append(payload, le16(p.x, 0, p.x, 0, 2, 1, 16, 0, 4)...)
		payload = append(payload, p.lo, p.hi, 0, 0)
	}
	return rdptest.ShareData(pdu.PDUType2Update, 0, payload)
}

// pointerOnlyPaint is a fast-path PDU whose one update hides the
// pointer, so the client runs a paint batch with no drawing in it.
var pointerOnlyPaint = []byte{0, 5, fastpath.UpdatePtrNull, 0, 0}

// screenDVC wraps a dynamic channel message on drdynvc, the second
// static channel, after rdpdr.
func screenDVC(p []byte) []byte {
	header := binary.LittleEndian.AppendUint32(nil, uint32(len(p)))
	header = binary.LittleEndian.AppendUint32(header, 3)
	return rdptest.SendData(rdptest.FirstChannel+1, append(header, p...))
}

// gfxOpen opens the graphics channel as dynamic channel 8.
func gfxOpen() []byte { return screenDVC(append(append([]byte{0x10, 8}, egfx.ChannelName...), 0)) }

// gfxClose closes dynamic channel 8.
func gfxClose() []byte { return screenDVC([]byte{0x40, 8}) }

// gfxMessage sends graphics commands on channel 8 in one uncompressed
// segment.
func gfxMessage(commands ...[]byte) []byte {
	return screenDVC(slices.Concat(append([][]byte{{0x30, 8, 0xe0, 4}}, commands...)...))
}

// gfxCommand builds a graphics command: its ID, no flags, its length
// and its body.
func gfxCommand(id uint16, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return slices.Concat(le16(id, 0), binary.LittleEndian.AppendUint32(nil, uint32(8+len(b))), b)
}

// gfxSurface creates surface 1, width pixels wide and one high in XRGB,
// and maps it to the top left of the desktop.
func gfxSurface(width uint16) []byte {
	return gfxMessage(
		gfxCommand(9, le16(1, width, 1), []byte{0x20}),
		gfxCommand(15, le16(1, 0, 0, 0, 0, 0)))
}

// gfxFill fills columns x0 up to x1 of surface 1 with the colour r, g
// and b.
func gfxFill(x0, x1 uint16, r, g, b byte) []byte {
	return gfxMessage(gfxCommand(4, le16(1), []byte{b, g, r, 0xff}, le16(1, x0, 0, x1, 1)))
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
// after the session drew, over the graphics pipeline and with an
// ordinary update, after a reactivation the server draws during,
// and after reconnects at the same and at another size before anything
// is drawn: each time the current connection's framebuffer, without the
// server drawing again. It runs only through scripts/gui-window-test.sh.
func TestSessionScreenWindow(t *testing.T) {
	if !inScreenProcess(t) {
		return
	}
	opts := &rdp.Options{GFX: true, AutoReconnect: true, MaxReconnectAttempts: 1}
	c, server, peer := screenSession(t, opts)
	var samples screenSamples
	red, green, blue, none := [4]byte{255, 0, 0, 255}, [4]byte{0, 255, 0, 255}, [4]byte{0, 0, 255, 255}, [4]byte{0, 0, 0, 255}

	screenSend(t, c, peer, gfxOpen(), gfxSurface(1), gfxFill(0, 1, 0, 0, 255), gfxClose(), screenBitmaps(0, 248, 1))
	g := newGame(c, opts, windowW, windowH)
	viewer := c.GetOnReconnected()
	samples.expect("attached after the session drew", g, blue, red)
	screenSend(t, c, peer, screenBitmaps(224, 7, 0))
	samples.expect("an ordinary update", g, green)

	rdptest.Reactivate(t, peer.TLS, screenBitmaps(0, 248, 0))
	screenSend(t, c, peer)
	samples.expect("drawn during a reactivation", g, red)
	screenSend(t, c, peer, screenBitmaps(224, 7, 0))
	samples.expect("an update before the connection drops", g, green)

	awaitReconnect(t, c, viewer, peer.Raw.Close)
	samples.expect("reconnected at the same size", g, none)
	peer = server.Next(t, msgTimeout)
	screenSend(t, c, peer, screenBitmaps(0, 248, 0))
	samples.expect("drawn after reconnecting", g, red)

	awaitReconnect(t, c, viewer, func() error {
		return c.ResizeMulti([]disp.MonitorLayout{{Flags: 1, Width: 400, Height: 300}})
	})
	samples.expect("reconnected at another size", g, none)
	g.mu.Lock()
	w, h := g.width, g.height
	g.mu.Unlock()
	if w != 400 || h != 300 {
		t.Errorf("after reconnecting at 400x300 the viewer is %dx%d", w, h)
	}
	samples.check(t)
}

// reactivateAt starts a reactivation at another desktop size on an
// established session and sends draw where a server draws the new
// desktop: after the client's Font List and before the Font Map that
// ends the reactivation, which the returned function sends.
func reactivateAt(t *testing.T, peer *rdptest.Session, width, height uint16, draw ...[]byte) (finish func()) {
	t.Helper()
	exchange := func(read int, messages ...[]byte) {
		t.Helper()
		for range read {
			if _, err := rdptest.ReadTPKT(peer.TLS); err != nil {
				t.Fatal(err)
			}
		}
		for _, m := range messages {
			if _, err := peer.TLS.Write(m); err != nil {
				t.Fatal(err)
			}
		}
	}
	exchange(0, rdptest.DeactivateAll(), rdptest.DesktopDemandActive(width, height, 32))
	exchange(4, rdptest.Synchronize(), rdptest.Cooperate()) // after Confirm Active, Synchronize and two Controls
	exchange(2, draw...)                                    // after Input Synchronize and Font List
	return func() { exchange(0, rdptest.FontMap()) }
}

// TestSessionDirtyWindow checks that an ordinary update reaches the
// screen through the area it changed alone. The test paints a mark on
// the viewer's screen that the framebuffer does not hold, so a copy of
// the whole frame would remove it. One changed pixel leaves the mark.
// Two rectangles in one batch, the second drawn twice, show their last
// colours and the framebuffer's pixel between them, which a mark
// covered. During a reactivation at another size the first update makes
// the viewer take the framebuffer's size, before OnResize, and after it
// one pixel changes alone again. It runs only through
// scripts/gui-window-test.sh.
func TestSessionDirtyWindow(t *testing.T) {
	if !inScreenProcess(t) {
		return
	}
	opts := &rdp.Options{}
	c, _, peer := screenSession(t, opts)
	g := newGame(c, opts, windowW, windowH)
	var samples screenSamples
	red, green, blue := [4]byte{255, 0, 0, 255}, [4]byte{0, 255, 0, 255}, [4]byte{0, 0, 255, 255}
	mark, none := [4]byte{255, 0, 255, 255}, [4]byte{0, 0, 0, 255}
	paint := func(x int) {
		g.mu.Lock()
		writeRect(g.screen, image.Rect(x, 0, x+1, 1), mark[:])
		g.mu.Unlock()
	}

	screenSend(t, c, peer, screenBitmaps(0, 248, 0, 1, 2, 3, 4, 5))
	samples.expect("six pixels", g, red, red, red, red, red, red)
	paint(5)
	screenSend(t, c, peer, screenBitmaps(224, 7, 0))
	samples.expect("one changed pixel", g, green, red, red, red, red, mark)
	paint(2)
	g.mu.Lock()
	g.fbBuf = nil // as in a viewer that attached before the session had a framebuffer
	g.mu.Unlock()
	screenSend(t, c, peer, screenPixels(screenPixel{1, 224, 7}, screenPixel{3, 224, 7}, screenPixel{3, 31, 0}))
	samples.expect("two rectangles in one batch", g, green, green, red, blue, red, mark)

	finish := reactivateAt(t, peer, 400, 300, screenBitmaps(0, 248, 0))
	size := func() (int, int) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.width, g.height
	}
	for deadline := time.Now().Add(msgTimeout); ; time.Sleep(time.Millisecond) {
		if w, h := size(); w == 400 && h == 300 {
			break
		}
		if time.Now().After(deadline) {
			w, h := size()
			finish()
			t.Fatalf("the viewer is %dx%d after the reactivation's first update, want 400x300 before OnResize", w, h)
		}
	}
	samples.expect("drawn during a reactivation at another size", g, red, none)
	finish()
	screenSend(t, c, peer)
	paint(1)
	screenSend(t, c, peer, screenBitmaps(224, 7, 0))
	samples.expect("one changed pixel at the new size", g, green, mark)
	samples.check(t)
}

// checkShown checks that Draw reports each frame that draw sends once, while
// the times are wanted, and that a window that does not draw keeps few.
func checkShown(t *testing.T, c *rdp.Client, g *game, draw func()) {
	t.Helper()
	screen := ebiten.NewImage(windowW, windowH)
	shown := func(when string, want int) {
		t.Helper()
		if stats := c.Stats(); stats.Shown.Count() != want {
			t.Errorf("%s: %d frames shown, want %d", when, stats.Shown.Count(), want)
		}
	}
	draw()
	g.Draw(screen)
	shown("times not wanted", 0)
	c.TimeShownFrames(true)
	draw()
	shown("before Draw", 0)
	g.Draw(screen)
	shown("after Draw", 1)
	g.Draw(screen)
	shown("after another Draw", 1)
	g.mu.Lock()
	g.unshown = make([]time.Time, maxUnshown)
	g.mu.Unlock()
	draw()
	g.Draw(screen)
	shown("a window that did not draw", 1+maxUnshown)
}

// TestPackedGraphicsWindow checks that a packed opaque source can go
// straight to the screen, even if the decoder reuses it at once. Zero
// alpha still needs repair without changing the source or partial alpha.
func TestPackedGraphicsWindow(t *testing.T) {
	if !inScreenProcess(t) {
		return
	}
	const width = 9
	g := &game{width: width, height: 2, screen: ebiten.NewImage(width, 2)}
	var samples screenSamples
	color := [4]byte{11, 22, 33, 255}
	row := bytes.Repeat(color[:], width)
	want := make([][4]byte, width)
	for i := range want {
		want[i] = color
	}
	data := bytes.Repeat(row, 2)
	g.drawStrided(0, 0, width, 2, data, len(row))
	clear(data)
	samples.expect("packed", g, want...)
	if len(g.fbBuf) != 0 {
		t.Errorf("packed opaque upload used %d bytes of scratch space", len(g.fbBuf))
	}
	for i := range width {
		data = bytes.Clone(row)
		data[i*4+3] = 0
		g.drawStrided(0, 0, width, 1, data, len(row)+4)
		if data[i*4+3] != 0 {
			t.Errorf("changed source pixel %d", i)
		}
		samples.expect("zero alpha", g, want...)
	}
	padded := slices.Concat(row, []byte{127, 127, 127, 127}, row)
	padded[3] = 77
	want[0][3] = 77
	g.drawStrided(0, 0, width+1, 2, padded, len(row)+4)
	samples.expect("clipped and padded", g, want...)
	samples.check(t)
}

// TestSessionGraphicsWindow mixes the graphics channel's strided
// rectangles with ordinary bitmap updates on the top row's first three
// pixels: ordinary updates while the channel is open and after it
// closes, a fill between them, and a paint with only a pointer change.
// The viewer shows each update without a refresh, and neither path
// covers the other's newer pixels. It runs only through
// scripts/gui-window-test.sh.
func TestSessionGraphicsWindow(t *testing.T) {
	if !inScreenProcess(t) {
		return
	}
	opts := &rdp.Options{GFX: true}
	c, _, peer := screenSession(t, opts)
	g := newGame(c, opts, windowW, windowH)
	var samples screenSamples
	red, green, blue, white := [4]byte{255, 0, 0, 255}, [4]byte{0, 255, 0, 255}, [4]byte{0, 0, 255, 255}, [4]byte{255, 255, 255, 255}

	screenSend(t, c, peer, gfxOpen(), gfxSurface(3), gfxFill(0, 3, 0, 0, 255))
	samples.expect("a graphics fill", g, blue, blue, blue)
	screenSend(t, c, peer, screenBitmaps(224, 7, 0, 2))
	samples.expect("ordinary updates with the channel open", g, green, blue, green)
	screenSend(t, c, peer, gfxFill(1, 2, 255, 0, 0))
	samples.expect("a graphics fill between them", g, green, red, green)
	g.mu.Lock()
	carried := !g.dirty.Empty()
	g.mu.Unlock()
	if carried {
		t.Error("the ordinary updates' batch left its mark for the batches after it")
	}
	if types := screenSend(t, c, peer, pointerOnlyPaint); !slices.Equal(types, []byte{rdp.PointerNull}) {
		t.Errorf("the pointer-only paint made pointer updates %v, want one PointerNull", types)
	}
	samples.expect("a paint with only a pointer change", g, green, red, green)
	screenSend(t, c, peer, gfxClose(), screenBitmaps(255, 255, 1))
	samples.expect("an ordinary update after the channel closed", g, green, white, green)
	checkShown(t, c, g, func() { screenSend(t, c, peer, screenBitmaps(255, 255, 1)) })
	samples.check(t)
}
