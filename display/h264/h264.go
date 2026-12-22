// Package h264 finds an H.264 decoder on this computer for viewers that
// draw the session themselves. It loads installed libraries at runtime and
// ships none.
package h264

import (
	_ "embed" // the test clip
	"errors"
	"fmt"

	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// Decoder is a kind of H.264 decoder that works on this computer.
type Decoder struct {
	Name string                           // such as "OpenH264 2.6.0"
	New  func() (egfx.H264Decoder, error) // starts a decoder for one stream
}

// ErrNone reports that no decoder works on this computer.
var ErrNone = errors.New("no usable H.264 decoder")

// backends lists the loaders of each kind of decoder, best first.
var backends = []struct {
	name string
	load func() (Decoder, error)
}{
	{"OpenH264", loadOpenH264},
}

// Find returns the best decoder that loads and decodes the test clips to
// the right colours. Otherwise its error is an [ErrNone] that says what
// failed for each kind.
func Find() (Decoder, error) {
	failed := ErrNone
	for _, b := range backends {
		dec, err := b.load()
		if err == nil {
			err = check(dec)
		}
		if err == nil {
			return dec, nil
		}
		failed = fmt.Errorf("%w; %s: %w", failed, b.name, err)
	}
	return Decoder{}, failed
}

// The test clips hold two pictures of 64×48 pixels each: a key picture of
// four colour quarters, and one that refers to it, in which they have
// rotated. scripts/h264-testclip.py makes them.
var (
	//go:embed testclip/key.h264
	clipKey []byte
	//go:embed testclip/next.h264
	clipNext []byte
	//go:embed testclip/high-key.h264
	highKey []byte
	//go:embed testclip/high-next.h264
	highNext []byte
)

// Size of the test clip's pictures.
const (
	clipWidth  = 64
	clipHeight = 48
)

// clipColours holds the Y, U and V of the key picture's quarters, from
// left to right and top to bottom.
var clipColours = [4][3]int{{53, 99, 255}, {182, 29, 12}, {17, 255, 116}, {191, 128, 128}}

// check decodes the test clips in the Baseline and the High profile. Each
// picture must come out with its own data, as a session cannot wait for
// the next one.
func check(d Decoder) error {
	if err := checkClip(d, clipKey, clipNext); err != nil {
		return fmt.Errorf("baseline: %w", err)
	}
	if err := checkClip(d, highKey, highNext); err != nil {
		return fmt.Errorf("high profile: %w", err)
	}
	return nil
}

// checkClip decodes one test clip with a new decoder.
func checkClip(d Decoder, units ...[]byte) error {
	dec, err := d.New()
	if err != nil {
		return err
	}
	defer dec.Close()
	for i, unit := range units {
		pic, err := dec.Decode(unit)
		if err != nil {
			return fmt.Errorf("test picture %d: %w", i, err)
		}
		if err := checkPicture(pic, i); err != nil {
			return fmt.Errorf("test picture %d: %w", i, err)
		}
	}
	return nil
}

// checkPicture compares the middle of each quarter with its colour, with
// the quarters rotated by the given number of places.
func checkPicture(pic *egfx.H264Picture, rotated int) error {
	if pic.Width != clipWidth || pic.Height != clipHeight {
		return fmt.Errorf("size %dx%d, want %dx%d", pic.Width, pic.Height, clipWidth, clipHeight)
	}
	for q := range clipColours {
		x, y := clipWidth/4+q%2*clipWidth/2, clipHeight/4+q/2*clipHeight/2
		chroma := y/2*pic.UVStride + x/2
		got := [3]int{int(pic.Y[y*pic.YStride+x]), int(pic.U[chroma]), int(pic.V[chroma])}
		want := clipColours[(q+rotated)%len(clipColours)]
		for i := range got {
			if diff := got[i] - want[i]; diff < -4 || diff > 4 {
				return fmt.Errorf("quarter %d has YUV %v, want %v", q, got, want)
			}
		}
	}
	return nil
}
