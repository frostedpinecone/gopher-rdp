//go:build gui

package gui

import (
	"fmt"
	"os"
	"testing"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/hajimehoshi/ebiten/v2"
)

const (
	// timingWidth and timingHeight match the desktop measurements.
	timingWidth = 1280
	// timingHeight is eight rows of 128-pixel tiles.
	timingHeight = 1024
	// timingFrames is the number of frames in each histogram.
	timingFrames = 60
)

// timingWindow draws through the viewer's normal Draw. Update drives a
// loopback server instead of polling local input. One frame at a time
// keeps a slow renderer from building up a queue of unshown frames.
type timingWindow struct {
	*game
	peer     *rdptest.Session
	sent     int
	since    rdp.Stats
	results  []rdp.Stats
	deadline time.Time
}

// Update sends the next fill once Draw has shown the previous one.
func (w *timingWindow) Update() error {
	now := w.client.Stats()
	if time.Now().After(w.deadline) {
		return fmt.Errorf("sent %d frames, drew %d, showed %d", w.sent, now.Drawn.Count(), now.Shown.Count())
	}
	if now.Drawn.Count() < w.sent || now.Shown.Count() < w.sent {
		return nil
	}
	if w.sent > 0 && w.sent%timingFrames == 0 {
		w.results = append(w.results, now.Since(&w.since))
		w.since = now
		if len(w.results) == 4 {
			return ebiten.Termination
		}
	}
	w.sent++
	id := le16(clampU16(w.sent), 0)
	value := byte(w.sent)
	var packet []byte
	if len(w.results) == 0 {
		packet = rdptest.Frame(1, 0, value)
	} else {
		rects := le16(1, 1, 0, 2, 1)
		switch len(w.results) {
		case 2:
			rects = le16(1, 0, 0, timingWidth, timingHeight)
		case 3:
			rects = le16(80)
			for y := uint16(0); y < timingHeight; y += 128 {
				for x := uint16(0); x < timingWidth; x += 128 {
					rects = append(rects, le16(x, y, x+128, y+128)...)
				}
			}
		}
		packet = gfxMessage(
			gfxCommand(egfx.CmdStartFrame, le16(0, 0), id),
			gfxCommand(egfx.CmdSolidFill, le16(1), []byte{value, 128, 64, 255}, rects),
			gfxCommand(egfx.CmdEndFrame, id))
	}
	_, err := w.peer.TLS.Write(packet)
	return err
}

// TestGraphicsTimingWindow measures the same Drawn and Shown histograms
// as the CLI. Run it alone in a fresh process on a private display.
func TestGraphicsTimingWindow(t *testing.T) {
	requireWindowTest(t)
	if os.Getenv(windowScreenEnv) != t.Name() {
		t.Skip("run this measurement alone with " + windowScreenEnv + "=" + t.Name())
	}
	server := rdptest.Listen(t)
	opts := &rdp.Options{Host: "127.0.0.1", Port: server.Port(), Username: "test", GFX: true,
		Width: timingWidth, Height: timingHeight, NoDPR: true}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	peer := server.Next(t, msgTimeout)
	g := newGame(c, opts, timingWidth, timingHeight)
	c.TimeShownFrames(true)
	screenSend(t, c, peer, gfxOpen(), gfxMessage(
		gfxCommand(egfx.CmdCreateSurface, le16(1, timingWidth, timingHeight), []byte{egfx.PixelFormatXRGB8888}),
		gfxCommand(egfx.CmdMapSurfaceToOutput, le16(1, 0, 0, 0, 0, 0))))
	w := &timingWindow{game: g, peer: peer, since: c.Stats(), deadline: time.Now().Add(40 * time.Second)}
	if err := runWindow(w, timingWidth, timingHeight, true, "graphics timing"); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"ordinary pixel", "EGFX pixel", "EGFX full", "EGFX tiles"} {
		if i >= len(w.results) {
			t.Fatalf("no results for %s", name)
		}
		r := &w.results[i]
		if r.Drawn.Count() != timingFrames || r.Shown.Count() != timingFrames {
			t.Fatalf("%s: drew %d, showed %d", name, r.Drawn.Count(), r.Shown.Count())
		}
		t.Logf("%s: Drawn %v %v, Shown %v %v", name, r.Drawn.Quantile(.5), r.Drawn.Quantile(.95),
			r.Shown.Quantile(.5), r.Shown.Quantile(.95))
	}
}
