package web

import (
	"bytes"
	"testing"
)

// TestResamplePCM checks signed levels, channel mixing and interpolation.
func TestResamplePCM(t *testing.T) {
	u8 := PCMFormat{Rate: 8000, Channels: 1, Bits: 8}
	s16 := PCMFormat{Rate: 8000, Channels: 1, Bits: 16}
	s24 := PCMFormat{Rate: 8000, Channels: 1, Bits: 24}
	stereo := PCMFormat{Rate: 8000, Channels: 2, Bits: 16}
	faster := PCMFormat{Rate: 16000, Channels: 1, Bits: 8}
	tests := []struct {
		name     string
		from, to PCMFormat
		in, want []byte
	}{
		{"8 to 16", u8, s16, []byte{0, 64, 128, 192, 255}, []byte{0, 128, 0, 192, 0, 0, 0, 64, 0, 127}},
		{"16 to 24", s16, s24, []byte{1, 128, 255, 127}, []byte{0, 1, 128, 0, 255, 127}},
		{"24 to 8", s24, u8, []byte{0, 0, 192, 0, 0, 64, 255, 255, 127}, []byte{64, 192, 255}},
		{"average", stereo, s16, []byte{0, 64, 0, 192, 0, 0, 0, 128}, []byte{0, 0, 0, 192}},
		{"duplicate", s16, stereo, []byte{1, 2, 3}, []byte{1, 2, 1, 2}},
		{"upsample", u8, faster, []byte{0, 64, 128, 192}, []byte{0, 28, 64, 96, 128, 164, 192, 196}},
		{"downsample", faster, u8, []byte{1, 2, 3, 4, 5}, []byte{1, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResamplePCM(tt.in, tt.from, tt.to); !bytes.Equal(got, tt.want) {
				t.Fatalf("got %x, want %x", got, tt.want)
			}
		})
	}
}

// TestPCMFormatLimits checks both sides of the conversion and the exact
// output byte budget before allocating an expanded audio block.
func TestPCMFormatLimits(t *testing.T) {
	valid := PCMFormat{Rate: 192000, Channels: 8, Bits: 24}
	pcm := make([]byte, 25*valid.bytesPerFrame())
	if got := ResamplePCM(pcm, valid, valid); !bytes.Equal(got, pcm) {
		t.Fatalf("valid upper limits produced %d bytes", len(got))
	}
	for _, bad := range []PCMFormat{
		{0, 1, 16}, {7999, 1, 16}, {192001, 1, 16},
		{192000, 0, 16}, {192000, 9, 16}, {192000, 1, 12},
	} {
		if got := ResamplePCM(pcm, bad, valid); got != nil {
			t.Errorf("accepted source %+v", bad)
		}
		if got := ResamplePCM(pcm, valid, bad); got != nil {
			t.Errorf("accepted destination %+v", bad)
		}
	}
	mono := PCMFormat{Rate: 8000, Channels: 1, Bits: 16}
	if got := convertPCM(pcm[:2], mono, valid, 576); len(got) != 576 {
		t.Fatalf("got %d bytes at the limit, want 576", len(got))
	}
	if got := convertPCM(pcm[:2], mono, valid, 575); got != nil {
		t.Fatalf("converted %d bytes over the limit", len(got))
	}
}
