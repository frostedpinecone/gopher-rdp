package h264

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// openLibrary returns OpenH264, or skips the test where it is missing.
func openLibrary(t *testing.T) Decoder {
	t.Helper()
	d, err := loadOpenH264()
	if err != nil {
		t.Skipf("OpenH264 is not installed: %v", err)
	}
	return d
}

// TestOpenH264 finds the installed library and decodes a test clip
// through it, twice in turn, since each decoder has a stream of its own.
func TestOpenH264(t *testing.T) {
	want := openLibrary(t)
	d, err := Find()
	if err != nil || d.Name != want.Name || !strings.HasPrefix(d.Name, "OpenH264 2.") {
		t.Fatalf("found %q, %v, want %q", d.Name, err, want.Name)
	}
	var decs [2]egfx.H264Decoder
	for i := range decs {
		if decs[i], err = d.New(); err != nil {
			t.Fatal(err)
		}
		defer decs[i].Close()
	}
	for i, unit := range [][]byte{clipKey, clipNext} {
		for _, dec := range decs {
			pic, err := dec.Decode(unit)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkPicture(pic, i); err != nil {
				t.Error(err)
			}
		}
	}
}

// TestOpenH264Damage gives a decoder nothing, noise, and a picture whose
// reference is missing. Each is an error, and the decoder still takes the
// next key picture. A closed decoder refuses input.
func TestOpenH264Damage(t *testing.T) {
	dec, err := openLibrary(t).New()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Decode(nil); !errors.Is(err, egfx.ErrNoPicture) {
		t.Errorf("no input gave %v, want %v", err, egfx.ErrNoPicture)
	}
	for name, unit := range map[string][]byte{
		"noise": {0, 0, 0, 1, 0x65, 1, 2, 3}, "a picture without its reference": clipNext,
	} {
		if pic, err := dec.Decode(unit); err == nil {
			t.Errorf("%s gave a picture of %dx%d", name, pic.Width, pic.Height)
		}
	}
	pic, err := dec.Decode(clipKey)
	if err != nil {
		t.Fatalf("a key picture after damage: %v", err)
	}
	if err := checkPicture(pic, 0); err != nil {
		t.Error(err)
	}
	dec.Close()
	dec.Close()
	if _, err := dec.Decode(clipKey); err == nil {
		t.Error("a closed decoder took a picture")
	}
}

// wrongDecoder returns a fixed picture, or fails.
type wrongDecoder struct {
	pic *egfx.H264Picture
	err error
}

// Decode returns the fixed picture and error.
func (d wrongDecoder) Decode([]byte) (*egfx.H264Picture, error) { return d.pic, d.err }

// Close does nothing.
func (wrongDecoder) Close() {}

// TestFindOrder replaces the backends: the first one that decodes the
// clip correctly wins, and one that fails to load, decodes wrongly or
// gives another size is passed over and named in the error.
func TestFindOrder(t *testing.T) {
	saved := backends
	defer func() { backends = saved }()
	grey := make([]byte, clipWidth*clipHeight)
	fixed := func(name string, pic *egfx.H264Picture, err error) func() (Decoder, error) {
		return func() (Decoder, error) {
			return Decoder{Name: name, New: func() (egfx.H264Decoder, error) { return wrongDecoder{pic, err}, nil }}, nil
		}
	}
	type backend = struct {
		name string
		load func() (Decoder, error)
	}
	backends = []backend{
		{"missing", func() (Decoder, error) { return Decoder{}, errors.New("not installed") }},
		{"broken", fixed("broken", nil, errors.New("cannot decode"))},
		{"small", fixed("small", &egfx.H264Picture{Width: 16, Height: 16}, nil)},
		{"grey", fixed("grey", &egfx.H264Picture{Width: clipWidth, Height: clipHeight, YStride: clipWidth, UVStride: clipWidth / 2,
			Y: grey, U: grey, V: grey}, nil)},
	}
	_, err := Find()
	if !errors.Is(err, ErrNone) {
		t.Fatalf("found a decoder among broken ones: %v", err)
	}
	for _, want := range []string{"missing: not installed", "broken: baseline: test picture 0: cannot decode", "small: ", "grey: "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not mention %q", err, want)
		}
	}
	library := openLibrary(t)
	backends = slices.Concat(backends, []backend{
		{"good", func() (Decoder, error) { return library, nil }}, {"later", fixed("later", nil, nil)},
	})
	if d, err := Find(); err != nil || d.Name != library.Name {
		t.Errorf("found %q, %v, want %q", d.Name, err, library.Name)
	}
}
