//go:build race

package rdp

import (
	"bytes"
	"fmt"
	"image"
	"os"
	"sync"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// TestFramebufferDuringDraw races each snapshot with one whole-screen
// write. A bitmap callback must also be able to read the finished image.
func TestFramebufferDuringDraw(t *testing.T) {
	for _, name := range []string{"bitmap", "order", "dump", "graphics", "surface"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			f := newBitmapFixture(t)
			c := f.c
			c.opts = &Options{}
			c.log = discardLogger
			before, _, _ := c.FramebufferTopDown()
			want := bytes.Repeat([]byte{1, 2, 3, 255}, 16)
			wire := bytes.Repeat([]byte{3, 2, 1, 0}, 16)
			var callback []byte
			c.OnBitmap(func(*BitmapUpdate) { callback, _, _ = c.FramebufferTopDown() })
			draw := func() {
				c.processBitmapRects([]pdu.BitmapData{{Width: 4, Height: 4, DestRight: 3, DestBottom: 3, BitsPerPixel: 32, Data: wire}})
			}
			switch name {
			case "order", "dump":
				want = bytes.Repeat([]byte{255}, 64)
				draw = func() {
					s := orders.InitialState()
					s.DstBlt = orders.DstBltState{Width: 4, Height: 4, Rop: 0xff}
					f.draw(orders.OrderDstBlt, nil, &s)
				}
			case "graphics":
				h := egfx.NewHandler(func([]byte) error { return nil }, discardLogger)
				defer h.Close()
				c.connectGraphicsOutput(h)
				draw = func() {
					h.ProcessPDU([]byte{0xe0, 4, 9, 0, 0, 0, 15, 0, 0, 0, 1, 0, 4, 0, 4, 0, 32,
						15, 0, 0, 0, 20, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
						4, 0, 0, 0, 24, 0, 0, 0, 1, 0, 3, 2, 1, 255, 1, 0, 0, 0, 0, 0, 4, 0, 4, 0})
				}
			case "surface":
				draw = func() { c.handleSurfaceBits(0, 0, 32, 0, 4, 4, wire) }
			}
			var wg sync.WaitGroup
			wg.Go(draw)
			got := readDuringDraw(t, c, name)
			wg.Wait()
			if !bytes.Equal(callback, want) {
				t.Fatalf("callback saw %x, want %x", callback, want)
			}
			if name == "dump" {
				before, want = ppmPixels(before), ppmPixels(want)
			}
			if !bytes.Equal(got, before) && !bytes.Equal(got, want) {
				t.Fatalf("mixed screen %x", got)
			}
		})
	}
}

// ppmPixels packs the expected 4x4 image without alpha.
func ppmPixels(pixels []byte) []byte {
	out := []byte("P6\n4 4\n255\n")
	for i := 0; i < len(pixels); i += 4 {
		out = append(out, pixels[i:i+3]...)
	}
	return out
}

// readDuringDraw exercises each public copy path.
func readDuringDraw(t *testing.T, c *Client, name string) []byte {
	t.Helper()
	buf := make([]byte, 64)
	switch name {
	case "order":
		c.FramebufferWriteTopDown(buf)
	case "graphics":
		c.FramebufferWriteRectTopDown(buf, image.Rect(0, 0, 4, 4))
	case "dump":
		file, err := c.DumpFramebuffer()
		if err != nil {
			t.Fatal(err)
		}
		buf, err = os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
	default:
		buf, _, _ = c.FramebufferTopDown()
	}
	return buf
}

// TestFramebufferDuringReset reads the screen's size and its top-down
// copies while a reconnect clears a 4×4 framebuffer and the next
// connection installs a 6×6 one. Each read sees a whole screen or none.
// Only the race detector can see an access to the framebuffer outside
// framebufMu, so the test builds only with -race.
func TestFramebufferDuringReset(t *testing.T) {
	buf := make([]byte, 6*6*4)
	for _, tc := range []struct {
		name string
		read func(*Client) (int, int, bool) // the size, and whether the pixels fit it
	}{
		{"FramebufferDims", func(c *Client) (int, int, bool) {
			w, h := c.FramebufferDims()
			return w, h, true
		}},
		{"FramebufferTopDown", func(c *Client) (int, int, bool) {
			pixels, w, h := c.FramebufferTopDown()
			return w, h, len(pixels) == w*h*4
		}},
		{"FramebufferWriteTopDown", func(c *Client) (int, int, bool) {
			w, h := c.FramebufferWriteTopDown(buf)
			return w, h, true
		}},
		{"FramebufferWriteRectTopDown", func(c *Client) (int, int, bool) {
			r := c.FramebufferWriteRectTopDown(buf, image.Rect(0, 0, 6, 6))
			return r.Dx(), r.Dy(), true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(&Options{Host: "example.invalid", Username: "test", Width: 320, Height: 240})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.framebuf = NewFramebuffer(4, 4)
			stop, done := make(chan struct{}), make(chan struct{})
			var bad []string
			go func() {
				defer close(done)
				for {
					w, h, fits := tc.read(c)
					if whole := w == 0 && h == 0 || w == 4 && h == 4 || w == 6 && h == 6; !whole || !fits {
						bad = append(bad, fmt.Sprintf("%dx%d (pixels fit: %t)", w, h, fits))
					}
					select {
					case <-stop:
						return
					default:
					}
				}
			}()
			c.resetForReconnect()
			c.framebufMu.Lock()
			c.framebuf = NewFramebuffer(6, 6)
			c.framebufMu.Unlock()
			close(stop)
			<-done
			if len(bad) > 0 {
				t.Errorf("reads during the reset saw %v", bad)
			}
			if w, h, _ := tc.read(c); w != 6 || h != 6 {
				t.Errorf("after the next screen: %dx%d, want 6x6", w, h)
			}
		})
	}
}
