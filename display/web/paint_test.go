package web

import (
	"bytes"
	"math"
	"net/url"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// TestViewerOptions checks that neither a size nor a scale can wrap into
// a different valid value during connection setup.
func TestViewerOptions(t *testing.T) {
	opts := rdp.DefaultOptions()
	applyViewerOptions(opts, url.Values{
		"w": {"1920"}, "h": {"1080"}, "scale": {"150"}, "devscale": {"140"},
	})
	if opts.Width != 1920 || opts.Height != 1080 || opts.DesktopScaleFactor != 150 || opts.DeviceScaleFactor != 140 {
		t.Fatalf("got %dx%d, scales %d/%d", opts.Width, opts.Height, opts.DesktopScaleFactor, opts.DeviceScaleFactor)
	}
	for _, query := range []url.Values{
		{"w": {"65537"}, "h": {"600"}},
		{"w": {"640"}, "h": {"65537"}},
		{"scale": {"4294967396"}, "devscale": {"4294967476"}},
	} {
		got := *opts
		applyViewerOptions(&got, query)
		if got.Width != 1920 || got.Height != 1080 || got.DesktopScaleFactor != 150 || got.DeviceScaleFactor != 140 {
			t.Errorf("%v changed size or scales to %dx%d, %d/%d", query, got.Width, got.Height,
				got.DesktopScaleFactor, got.DeviceScaleFactor)
		}
	}
}

// TestStridedPixels checks a crop ending at the bottom of a surface.
func TestStridedPixels(t *testing.T) {
	src := []byte{1, 2, 3, 4, 99, 99, 99, 99, 5, 6, 7, 8}
	got := copyStridedPixels(1, 2, src, 8)
	src[0] = 9
	if !bytes.Equal(got, []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("packed rows got %v", got)
	}
	if got := copyStridedPixels(1, 2, src[:11], 8); got != nil {
		t.Fatalf("accepted partial last row %v", got)
	}
	if got := copyStridedPixels(1, 2, src, 3); got != nil {
		t.Fatalf("accepted overlapping rows %v", got)
	}
}

// TestH264Frame checks the complete wire bytes and rejects metadata
// that would corrupt the browser's region table or NAL offset.
func TestH264Frame(t *testing.T) {
	f := egfx.H264Frame{
		SurfaceID: 0x1234, CodecMode: 1,
		Left: 1, Top: 2, Right: 300, Bottom: 65535,
		Regions: []egfx.H264Region{{Left: 3, Top: 4, Right: 5, Bottom: 6, QPVal: 7, QualityVal: 8}},
		NALData: []byte{0, 0, 1, 0x65},
	}
	want := []byte{
		0x82, 28, 0x0a, 0x34, 0x12, 1, 1, 0, 2, 0, 44, 1, 255, 255, 1, 0,
		3, 0, 4, 0, 5, 0, 6, 0, 7, 8, 0, 0, 1, 0x65,
	}
	got := h264Frame(&f)
	clear(f.NALData)
	if !bytes.Equal(got, want) {
		t.Fatalf("H.264 frame got %x, want %x", got, want)
	}
	for _, invalid := range []egfx.H264Frame{
		{Left: -1}, {Right: math.MaxUint16 + 1}, {Regions: make([]egfx.H264Region, math.MaxUint16+1)},
	} {
		if got := h264Frame(&invalid); got != nil {
			t.Errorf("encoded out-of-range metadata in %d bytes", len(got))
		}
	}
}
