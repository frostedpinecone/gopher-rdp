//go:build gui

package gui

import (
	"bytes"
	"image"
	"image/color"
	"log/slog"
	"slices"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestStallNotice checks the notice's picture at scale 1 and 2: the
// accent mark, the panel, its outline and the text.
func TestStallNotice(t *testing.T) {
	for _, scale := range []float64{1, 2} {
		faces, err := newFormFaces(scale)
		if err != nil {
			t.Fatal(err)
		}
		img := renderStallNotice(faces.text, scale)
		b := img.Bounds()
		mark, mid := int(4*scale), b.Dy()/2
		for _, want := range []struct {
			at   image.Point
			c    color.RGBA
			part string
		}{
			{image.Pt(mark/2, mid), formAccent, "the mark"},
			{image.Pt(mark+int(7*scale), mid), formPanel, "the panel"},
			{image.Pt(b.Dx()-1, mid), formBorder, "the outline"},
		} {
			if got := img.RGBAAt(want.at.X, want.at.Y); got != want.c {
				t.Errorf("scale %v: %s at %v is %v, want %v", scale, want.part, want.at, got, want.c)
			}
		}
		lit := 0
		for i := 0; i < len(img.Pix); i += 4 {
			if (color.RGBA{img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3]}) == formText {
				lit++
			}
		}
		if lit < 50 {
			t.Errorf("scale %v: %d pixels have the text's colour, want the notice's words", scale, lit)
		}
	}
}

// TestStallNoticeAt checks where the notice goes: centred below the top,
// and at the left edge of a window too narrow for it.
func TestStallNoticeAt(t *testing.T) {
	for _, c := range []struct {
		window, notice int
		scale          float64
		want           image.Point
	}{
		{320, 200, 1, image.Pt(60, 10)},
		{321, 200, 1, image.Pt(60, 10)},
		{640, 400, 2, image.Pt(120, 20)},
		{100, 200, 1, image.Pt(0, 10)},
	} {
		if got := stallNoticeAt(c.window, c.notice, c.scale); got != c.want {
			t.Errorf("a %d-pixel notice in a %d-pixel window at scale %v is at %v, want %v",
				c.notice, c.window, c.scale, got, c.want)
		}
	}
}

// TestSessionStall runs the client's stall callback: the single-window
// viewer keeps what it says for its next picture, and still runs the
// callback that was set earlier.
func TestSessionStall(t *testing.T) {
	opts := &rdp.Options{Host: "session.test"}
	c, err := rdp.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	var earlier []bool
	c.OnStall(func(stalled bool) { earlier = append(earlier, stalled) })
	g := newGame(c, opts, windowW, windowH)
	defer g.closeInput()
	for _, stalled := range []bool{true, false} {
		c.GetOnStall()(stalled)
		g.mu.Lock()
		got := g.stalled
		g.mu.Unlock()
		if got != stalled {
			t.Errorf("after a report of stalled=%v the viewer keeps %v", stalled, got)
		}
	}
	if !slices.Equal(earlier, []bool{true, false}) {
		t.Errorf("the earlier callback got %v, want the stall and its end", earlier)
	}
}

// TestBrokerStall runs the client's stall callback: the broker tells
// every window of the stall and of its end, before the callback that was
// set earlier.
func TestBrokerStall(t *testing.T) {
	c, err := rdp.NewClient(&rdp.Options{Host: "session.test"})
	if err != nil {
		t.Fatal(err)
	}
	children := []*childProc{{writeCh: make(chan []byte, 2)}, {writeCh: make(chan []byte, 2)}}
	var earlier []bool
	c.OnStall(func(stalled bool) {
		earlier = append(earlier, stalled)
		if len(children[0].writeCh) != len(earlier) {
			t.Errorf("report %d reached the earlier callback before the windows", len(earlier))
		}
	})
	s := newBroker(c, &rdp.Options{}, []MonitorInfo{{Primary: true}, {}}, slog.New(slog.DiscardHandler), newRetryOptions(nil))
	s.children = children
	s.registerBrokerCallbacks(c)
	c.GetOnStall()(true)
	c.GetOnStall()(false)
	if !slices.Equal(earlier, []bool{true, false}) {
		t.Errorf("the earlier callback got %v, want the stall and its end", earlier)
	}
	for i, child := range children {
		for _, want := range [][]byte{{1}, {0}} {
			if len(child.writeCh) == 0 {
				t.Fatalf("window %d misses a message", i)
			}
			if kind, payload, err := ReadMsg(bytes.NewReader(<-child.writeCh), nil); err != nil ||
				kind != MsgStall || !bytes.Equal(payload, want) {
				t.Errorf("window %d got message %d %x, %v, want a stall message %x", i, kind, payload, err, want)
			}
		}
	}
}
