//go:build linux

package web

import (
	"bytes"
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

// webGL makes headless Chromium draw WebGL without a graphics card.
var webGL = []string{"--use-angle=swiftshader", "--enable-unsafe-swiftshader"}

// TestPageH264 plays the two pictures of display/h264's test clip, the
// second of which refers to the first, on pages that draw with a 2D canvas,
// with WebGL, and with a WebGL that takes no decoded pictures. All modes are
// one stream, so the first picture can come in another mode than the second.
// A chroma picture is not shown, and after a decoder error or the end of a
// stream the page goes on with the next key picture.
func TestPageH264(t *testing.T) {
	key, next := readClip(t, "key.h264"), readClip(t, "next.h264")
	for _, tt := range []struct {
		name, renderer string
		flags          []string
		script         string
		copies         bool // reads pixels back
	}{
		{"2d", "2d", nil, "", false},
		{"webgl2", "webgl2", webGL, "", false},
		{"webgl2 without frames", "webgl2", webGL, "window.refuseFrames = true;", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := h264Page{resizePage{openBrowser(t, tt.flags...), serveViewerPage(t)}}
			p.window(320, 240, 1)
			p.call("Page.enable", nil)
			p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": tt.script + countH264})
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
				p.picture(second, broken(key))
				waitFor(t, p.browserPage, "lastDecoder.state === 'closed'")
				p.unused(second, next, "green", "a decoder error")
				p.picture(second, key)
				p.expect("red", "a decoder error and a key picture")
			}
			p.confirm(320, 240)
			p.unused(modeAVC420, next, "red", "the end of the stream")
			p.answers(key, next)
			p.regions(key, next)
			p.larger(key, readClip(t, "page.h264"))
			var copies int
			if p.eval("copies", &copies); (copies > 0) != tt.copies {
				t.Errorf("the page read %d areas back, want any: %t", copies, tt.copies)
			}
			if tt.renderer == "webgl2" {
				p.lostContext(key, next, tt.copies)
			}
			var refused int
			if p.eval("refused", &refused); refused > 1 {
				t.Errorf("the page uploaded %d pictures that WebGL does not take, want one attempt", refused)
			}
		})
	}
}

// countH264 counts the decoders that the page starts, how often it
// configures them, the decoded pictures that it draws or uploads, each of
// which converts the whole picture, and the areas that it reads back. With
// refuseFrames set, WebGL takes no decoded pictures, and the attempts are
// counted. It also asks whether the browser decodes the clip's H.264
// profile.
const countH264 = `
	VideoDecoder.isConfigSupported({codec: "avc1.42c00a"}).then(r => { window.supportsH264 = r.supported; });
	window.decoders = window.configurations = window.conversions = window.copies = window.refused = 0;
	window.VideoDecoder = class extends window.VideoDecoder {
		constructor(init) {
			const output = (frame) => window.slowDecoder ? setTimeout(() => init.output(frame), window.slowDecoder) : init.output(frame);
			super({...init, output});
			window.decoders++;
			window.lastDecoder = this;
		}
		configure(config) { super.configure(config); window.configurations++; }
	};
	const draw = CanvasRenderingContext2D.prototype.drawImage;
	CanvasRenderingContext2D.prototype.drawImage = function(source, ...rest) {
		if (source instanceof VideoFrame) window.conversions++;
		return draw.call(this, source, ...rest);
	};
	const read = CanvasRenderingContext2D.prototype.getImageData;
	CanvasRenderingContext2D.prototype.getImageData = function(...area) {
		window.copies++;
		return read.apply(this, area);
	};
	for (const gl of [WebGLRenderingContext, WebGL2RenderingContext]) {
		const upload = gl.prototype.texImage2D;
		gl.prototype.texImage2D = function(...args) {
			if (args[args.length - 1] instanceof VideoFrame) {
				if (window.refuseFrames) {
					window.refused++;
					throw new TypeError("no video frames");
				}
				window.conversions++;
			}
			return upload.apply(this, args);
		};
	}`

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

// TestPageAVCPicture converts pictures with start codes of both lengths, a
// delimiter, zeros after a unit and several parameter sets.
func TestPageAVCPicture(t *testing.T) {
	page, v := openBrowser(t), serveViewerPage(t)
	openViewer(t, page, v, "scancode")
	const sps, high, pps = "0x67, 0x42, 0xC0, 0x0A, 1", "0x67, 0x64, 0, 0x28, 2", "0x68, 3"
	for _, tt := range []struct{ name, in, want string }{
		{"key picture", "0, 0, 0, 1, 9, 0x10, 0, 0, 0, 1, " + sps + ", 0, 0, 1, " + pps + ", 0, 0, 0, 0, 1, 0x65, 0, 0, 3, 4",
			`true 0 0 0 5 67 42 c0 a 1 0 0 0 2 68 3 0 0 0 5 65 0 0 3 4 avc1.42c00a 1 42 c0 a ff e1 0 5 67 42 c0 a 1 1 0 2 68 3`},
		{"high profile, two sets", "0, 0, 1, " + high + ", 0, 0, 1, " + pps + ", 0, 0, 1, 0x68, 4, 0, 0, 1, 0x65, 5",
			`true 0 0 0 5 67 64 0 28 2 0 0 0 2 68 3 0 0 0 2 68 4 0 0 0 2 65 5 avc1.640028 1 64 0 28 ff e1 0 5 67 64 0 28 2 2 0 2 68 3 0 2 68 4 fd f8 f8 0`},
		{"key picture alone", "0, 0, 1, 0x65, 6", `true 0 0 0 2 65 6`},
		{"parameter sets alone", "0, 0, 1, " + sps + ", 0, 0, 1, " + pps, `false 0 0 0 5 67 42 c0 a 1 0 0 0 2 68 3`},
		{"other picture", "0, 0, 1, 0x61, 7, 0, 2, 0, 0", `false 0 0 0 4 61 7 0 2`},
		{"no unit", "1, 2, 0, 0, 1", `false`},
		{"short parameter set", "0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 1, 0, 0, 1, 0x65, 8", `true 0 0 0 2 67 1 0 0 0 2 68 1 0 0 0 2 65 8`},
	} {
		var got string
		page.eval(`(p => { const hex = a => Array.from(a, b => b.toString(16));
			return [p.key, ...hex(p.data)].concat(p.config ? [p.config.codec, ...hex(p.config.description)] : []).join(" ");
		})(avcPicture(Uint8Array.of(`+tt.in+`)))`, &got)
		if got != tt.want {
			t.Errorf("%s:\n got %s\nwant %s", tt.name, got, tt.want)
		}
	}
	// A length of more than one byte.
	var length []int
	page.eval(`(() => { const d = new Uint8Array(70004).fill(0xFF); d.set([0, 0, 1, 0x61]); return Array.from(avcPicture(d).data.subarray(0, 4)); })()`, &length)
	if want := []int{0, 1, 0x11, 0x71}; !slices.Equal(length, want) {
		t.Errorf("the length of 70001 bytes is written as %v, want %v", length, want)
	}
}

// TestPagePicture checks that the page tests decoders with the picture that
// scripts/h264-testclip.py makes for it.
func TestPagePicture(t *testing.T) {
	joined := strings.ReplaceAll(string(indexHTML), "\" +\n    \"", "")
	if !strings.Contains(joined, `"`+base64.StdEncoding.EncodeToString(readClip(t, "page.h264"))+`"`) {
		t.Error("the page's test picture is not testclip/page.h264")
	}
}

// broken returns a key picture with its parameter sets but no valid slice.
func broken(key []byte) []byte {
	slice := bytes.Index(key, []byte{0, 0, 1, 0x65}) + 4
	return append(bytes.Clone(key[:slice]), bytes.Repeat([]byte{0xFF}, 40)...)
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

// answers asks the page when it shows a frame: at once for bitmaps, and for
// H.264 only after the decoder has given the picture and it is painted.
func (p h264Page) answers(key, next []byte) {
	p.t.Helper()
	const decoding = 300 // milliseconds
	ask := func(stream, id byte) []byte { return []byte{wsMsgFrame, stream, id, 0, 0, 0, 0, 0, 0, 0} }
	answer := func(name string, want []byte) {
		p.t.Helper()
		if got := p.socket.next(p.t, wsMsgFrame); !slices.Equal(got, want) {
			p.t.Errorf("%s: the page answered % x, want % x", name, got, want)
		}
	}
	p.socket.out <- ask(frameH264, 1) // no decoder: not answered
	p.paint(8, 8, color.RGBA{R: 128, G: 128, B: 128, A: 255})
	p.socket.out <- ask(frameBitmaps, 2)
	answer("bitmaps", ask(frameBitmaps, 2))

	p.eval(fmt.Sprintf("window.slowDecoder = %d", decoding), nil)
	began := time.Now()
	p.picture(modeAVC420, key)
	p.socket.out <- ask(frameH264, 3)
	p.picture(modeAVC420, next)
	p.socket.out <- ask(frameH264, 4)
	answer("a key picture", ask(frameH264, 3))
	if took := time.Since(began); took < decoding*time.Millisecond {
		p.t.Errorf("the page answered after %v, before it had the picture", took)
	}
	answer("the next picture", ask(frameH264, 4))
	if got := p.corner(); got != "green" {
		p.t.Errorf("the page answered while it showed %s, want green", got)
	}
	p.eval("window.slowDecoder = 0", nil)
	p.socket.out <- ask(frameH264, 5) // after the picture was painted
	answer("a late request", ask(frameH264, 5))
}

// lostContext takes the page's WebGL context away and gives it back, as a
// crash of the graphics driver does. The page must ask for the picture and
// draw it, reading pixels back only if it did before.
func (p h264Page) lostContext(key, next []byte, copies bool) {
	p.t.Helper()
	p.confirm(320, 240)
	for len(p.socket.messages) > 0 {
		<-p.socket.messages
	}
	p.eval(`window.lose = document.querySelector("canvas").getContext("webgl2").getExtension("WEBGL_lose_context"); lose.loseContext()`, nil)
	time.Sleep(100 * time.Millisecond)
	p.picture(modeAVC420, key) // while there is nothing to draw on
	time.Sleep(100 * time.Millisecond)
	p.eval("lose.restoreContext()", nil)
	if got := p.socket.next(p.t, inputRedraw); len(got) != 1 {
		p.t.Errorf("the page asked for its picture with % x", got)
	}
	var before, now struct{ Uploads, Copies int }
	const counts = "({uploads: conversions, copies})"
	p.eval(counts, &before)
	p.paint(100, 100, color.RGBA{R: 255, A: 255})
	p.picture(modeAVC420, next)
	p.picture(modeAVC420, key)
	p.expect("red", "a restored context")
	if got := colourName(p.shown(104, 104)); got != "red" {
		p.t.Errorf("after a restored context a bitmap is %s, want red", got)
	}
	p.eval(counts, &now)
	if now.Uploads != before.Uploads+1 || (now.Copies > before.Copies) != copies {
		p.t.Errorf("after a restored context the page converted %d pictures and copied %d", now.Uploads-before.Uploads, now.Copies-before.Copies)
	}
}

// larger sends a key picture again and then one of 320×240 pixels, whose
// right upper quarter is green. The page must configure its decoder only for
// the other parameter sets.
func (p h264Page) larger(key, large []byte) {
	p.t.Helper()
	var before, now int
	p.eval("configurations", &before)
	p.picture(modeAVC420, key)
	p.expect("red", "the same key picture")
	if p.eval("configurations", &now); now != before {
		p.t.Errorf("the page configured its decoder %d times for the same stream", now-before)
	}
	p.picture(modeAVC420, large, 0, 0, 320, 240)
	deadline := time.Now().Add(3 * time.Second)
	for got := p.shown(200, 12); colourName(got) != "green"; got = p.shown(200, 12) {
		if time.Now().After(deadline) {
			p.t.Fatalf("the larger picture shows %v at its right, want green", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if p.eval("configurations", &now); now != before+1 {
		p.t.Errorf("the page configured its decoder %d times for a larger picture", now-before)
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
