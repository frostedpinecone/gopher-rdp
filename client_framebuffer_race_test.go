//go:build race

package rdp

import (
	"fmt"
	"image"
	"testing"
)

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
