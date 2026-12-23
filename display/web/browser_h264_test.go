//go:build linux

package web

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/color"
	"os"
	"slices"
	"strconv"
	"strings"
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
			waitFor(t, p.browserPage, "!!document.querySelector('canvas').getContext('"+tt.renderer+"') && window.supportsH264 !== undefined")
			var decodes bool
			if p.eval("window.supportsH264", &decodes); !decodes {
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
	VideoDecoder.isConfigSupported({codec: "avc1.4d0028"}).then(r => { window.supportsH264 = r.supported; });
	window.decoders = window.conversions = 0;
	window.VideoDecoder = class extends window.VideoDecoder {
		constructor(init) { super(init); window.decoders++; window.lastDecoder = this; }
	};
	const draw = CanvasRenderingContext2D.prototype.drawImage;
	CanvasRenderingContext2D.prototype.drawImage = function(source, ...rest) {
		if (source instanceof VideoFrame) window.conversions++;
		return draw.call(this, source, ...rest);
	};`

// inWorker returns a script that runs js at the start of the page's workers,
// and counts them.
func inWorker(js string) string {
	return `
	window.workers = 0;
	window.Blob = class extends window.Blob {
		constructor(parts, options) { super([` + strconv.Quote(js+";\n") + `, ...parts], options); }
	};
	window.Worker = class extends window.Worker {
		constructor(url) { super(url); window.workers++; }
	};`
}

// failingDecoder replaces the browser's H.264 decoder with one that accepts
// its configuration and then fails, as WebKitGTK 2.54.5's does.
const failingDecoder = `self.VideoDecoder = class {
	constructor(init) { this.init = init; }
	configure() {}
	decode() { setTimeout(() => this.init.error(new DOMException("no", "EncodingError"))); }
	flush() { return new Promise(() => {}); }
	close() {}
};`

// TestPageOffersH264 opens the page in browsers with different decoders. It
// may ask for H.264 as it connects only if a decoder answered with a picture
// by then. It must connect soon in any case, stay responsive while a decoder
// blocks, as WebKitGTK's first one can, and report one that works later. With
// ?noavc=1 or a monitor's number it must not try.
func TestPageOffersH264(t *testing.T) {
	page := openBrowser(t)
	page.call("Page.enable", nil)
	const block = "const start = Date.now(); while (Date.now() - start < 1500);"
	for _, tt := range []struct {
		name, script, query string
		asks, later         bool
		workers             int
	}{
		{name: "working", script: inWorker(""), asks: true, workers: 1},
		{name: "failing", script: inWorker(failingDecoder), workers: 1},
		{name: "silent", script: inWorker(`self.VideoDecoder = class { configure() {} decode() {} flush() { return Promise.resolve(); } };`), workers: 1},
		{name: "slow", script: inWorker(block), later: true, workers: 1},
		{name: "slow and failing", script: inWorker(block + failingDecoder), workers: 1},
		{name: "missing", script: inWorker("") + "delete window.VideoDecoder;"},
		{name: "no workers", script: inWorker("") + `window.Worker = class { constructor() { throw new Error("no"); } };`},
		{name: "client without H.264", script: inWorker(""), query: "&noavc=1"},
		{name: "monitor", script: inWorker(""), query: "&monitor=0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := serveViewerPage(t)
			added := page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": tt.script})
			var script struct{ Identifier string }
			if err := json.Unmarshal(added, &script); err != nil {
				t.Fatal(err)
			}
			opened := time.Now()
			page.call("Page.navigate", map[string]any{"url": v.url + "/?w=320&h=240&kb=scancode&nodpr=1" + tt.query})
			select {
			case query := <-v.queries:
				if asks := strings.Contains(query, "avc=1"); asks != tt.asks {
					t.Errorf("the page asked for H.264: %t, want %t", asks, tt.asks)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the page did not connect")
			}
			v.next(t, 0x0D)
			var workers int
			page.eval("workers", &workers)
			if waited := time.Since(opened); waited > 1300*time.Millisecond {
				t.Errorf("the page took %v to connect and answer", waited)
			}
			if workers != tt.workers {
				t.Errorf("the page started %d workers, want %d", workers, tt.workers)
			}
			within := 200 * time.Millisecond
			if strings.HasPrefix(tt.name, "slow") {
				within = 2*time.Second - time.Since(opened)
			}
			if later := v.told(inputH264, within); later != tt.later {
				t.Errorf("the page reported a decoder later: %t, want %t", later, tt.later)
			}
			page.call("Page.removeScriptToEvaluateOnNewDocument", map[string]any{"identifier": script.Identifier})
		})
	}
}

// told reports whether the page sends a message of a kind within a time.
func (v *viewerSocket) told(kind byte, within time.Duration) bool {
	timeout := time.After(within)
	for {
		select {
		case msg := <-v.messages:
			if len(msg) == 1 && msg[0] == kind {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// TestPagePicture checks that the page tests decoders with the key picture
// of the clip that display/h264 uses.
func TestPagePicture(t *testing.T) {
	joined := strings.ReplaceAll(string(indexHTML), "\" +\n    \"", "")
	if !strings.Contains(joined, `"`+base64.StdEncoding.EncodeToString(readClip(t, "key.h264"))+`"`) {
		t.Error("the page's test picture is not testclip/key.h264")
	}
}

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
