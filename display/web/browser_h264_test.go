//go:build linux

package web

import (
	"encoding/binary"
	"fmt"
	"image/color"
	"os"
	"slices"
	"testing"
	"time"
)

// Modes of an H.264 message to the page.
const (
	modeAVC420 = 0
	modeLuma   = 1 // the picture of an AVC444 update that is shown
	modeChroma = 2 // the one with its extra colour
)

// TestPageH264 plays the two pictures of display/h264's test clip, the
// second of which refers to the first, on a page that draws with a 2D
// canvas and on one that draws with WebGL. All modes are one stream, so
// the first picture can come in another mode than the second. A chroma
// picture is not shown, and after a decoder error or the end of a stream
// the page goes on with the next key picture.
func TestPageH264(t *testing.T) {
	key, next := readClip(t, "key.h264"), readClip(t, "next.h264")
	for _, tt := range []struct {
		renderer string
		flags    []string
	}{
		{"2d", nil},
		{"webgl2", []string{"--use-angle=swiftshader", "--enable-unsafe-swiftshader"}},
	} {
		t.Run(tt.renderer, func(t *testing.T) {
			p := h264Page{resizePage{openBrowser(t, tt.flags...), serveViewerPage(t)}}
			p.window(320, 240, 1)
			p.call("Page.enable", nil)
			p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": countH264})
			openViewer(t, p.browserPage, p.socket, "scancode")
			waitFor(t, p.browserPage, "!!document.querySelector('canvas').getContext('"+tt.renderer+"') && window.decodesH264 !== undefined")
			var decodes bool
			if p.eval("window.decodesH264", &decodes); !decodes {
				t.Skip("this browser has no H.264 decoder")
			}
			// The left upper quarter is red in the first picture and green
			// in the second, the right upper one green and then blue.
			for _, second := range []byte{modeAVC420, modeLuma} {
				for _, first := range []byte{modeAVC420, modeLuma, modeChroma} {
					when := fmt.Sprintf("the pictures in modes %d and %d", first, second)
					p.confirm(320, 240) // starts a new stream
					p.paint(8, 8, color.RGBA{R: 128, G: 128, B: 128, A: 255})
					p.picture(first, key)
					if first == modeChroma {
						p.stays("grey", "a first picture in mode 2")
					} else {
						p.expect("red", "a first picture")
					}
					p.picture(second, next)
					p.expect("green", when)
				}
				p.picture(second, append([]byte{0, 0, 0, 1, 0x67}, make([]byte, 40)...)) // no valid stream
				waitFor(t, p.browserPage, "lastDecoder.state === 'closed'")
				p.unused(second, next, "green", "a decoder error")
				p.picture(second, key)
				p.expect("red", "a decoder error and a key picture")
			}
			p.confirm(320, 240)
			p.unused(modeAVC420, next, "red", "the end of the stream")
			p.regions(key, next)
		})
	}
}

// countH264 counts the decoders that the page starts and the decoded
// pictures that it draws, each of which converts the whole picture. It
// also asks whether the browser decodes the page's H.264 profile.
const countH264 = `
	VideoDecoder.isConfigSupported({codec: "avc1.4d0028"}).then(r => { window.decodesH264 = r.supported; });
	window.decoders = window.conversions = 0;
	window.VideoDecoder = class extends window.VideoDecoder {
		constructor(init) { super(init); window.decoders++; window.lastDecoder = this; }
	};
	const draw = CanvasRenderingContext2D.prototype.drawImage;
	CanvasRenderingContext2D.prototype.drawImage = function(source, ...rest) {
		if (source instanceof VideoFrame) window.conversions++;
		return draw.call(this, source, ...rest);
	};`

// readClip returns a picture of the clip that display/h264 tests decoders
// with.
func readClip(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("../h264/testclip/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// h264Page is a viewer page that the test sends H.264 pictures of 64×48
// pixels to.
type h264Page struct{ resizePage }

// picture sends a picture that changes the regions given by their edges
// (left, top, right, bottom), or all of it.
func (p h264Page) picture(mode byte, nal []byte, edges ...uint16) {
	p.t.Helper()
	if len(edges) == 0 {
		edges = []uint16{0, 0, 64, 48}
	}
	msg := []byte{wsMsgH264, 1, 0, mode}
	for _, v := range []uint16{0, 0, 64, 48, uint16(len(edges) / 4)} { // destination, number of regions
		msg = binary.LittleEndian.AppendUint16(msg, v)
	}
	for region := range slices.Chunk(edges, 4) {
		for _, v := range region {
			msg = binary.LittleEndian.AppendUint16(msg, v)
		}
		msg = append(msg, 22, 100) // quantization, quality
	}
	p.socket.out <- append(msg, nal...)
}

// corner names the colour in the left upper quarter of the picture.
func (p h264Page) corner() string {
	p.t.Helper()
	return colourName(p.shown(12, 12))
}

// colourName names a colour by its strongest channel, since the page's
// colour matrix need not be the clip's.
func colourName(c color.RGBA) string {
	switch {
	case int(c.R) > int(c.G)+60 && int(c.R) > int(c.B)+60:
		return "red"
	case int(c.G) > int(c.R)+60 && int(c.G) > int(c.B)+60:
		return "green"
	case c.R == c.G && c.G == c.B && c.R > 0:
		return "grey"
	default:
		return "neither red, green nor grey"
	}
}

// unused sends a picture that refers to one no decoder has. The page
// must keep the corner's colour and start no decoder for it.
func (p h264Page) unused(mode byte, nal []byte, colour, after string) {
	p.t.Helper()
	var before, now int
	p.eval("decoders", &before)
	p.picture(mode, nal)
	p.stays(colour, after+" and a picture that refers to an earlier one")
	if p.eval("decoders", &now); now != before {
		p.t.Errorf("after %s the page started a decoder without a key picture", after)
	}
}

// regions sends a picture whose regions leave a gap, which must keep its
// colour. The page may convert the whole picture only once.
func (p h264Page) regions(key, next []byte) {
	p.t.Helper()
	p.picture(modeAVC420, key)
	p.expect("red", "a key picture")
	var before, now int
	p.eval("conversions", &before)
	// 16 pixels at the left edge, 16 at the right one, and a region that
	// starts where the picture ends.
	p.picture(modeAVC420, next, 0, 0, 16, 48, 48, 0, 64, 48, 64, 0, 80, 48)
	p.expect("green", "a picture with regions")
	if gap := p.shown(24, 12); colourName(gap) != "red" {
		p.t.Errorf("between the regions the page shows %v, want red", gap)
	}
	if p.eval("conversions", &now); now != before+1 {
		p.t.Errorf("the page converted one picture %d times", now-before)
	}
}

// expect waits until the corner has a colour.
func (p h264Page) expect(want, after string) {
	p.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for got := p.corner(); got != want; got = p.corner() {
		if time.Now().After(deadline) {
			p.t.Fatalf("after %s the corner is %s %v, want %s", after, got, p.shown(12, 12), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// stays checks that the corner keeps its colour for well over the time
// that a picture needs.
func (p h264Page) stays(want, after string) {
	p.t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := p.corner(); got != want {
		p.t.Fatalf("after %s the corner is %s %v, want %s", after, got, p.shown(12, 12), want)
	}
}
