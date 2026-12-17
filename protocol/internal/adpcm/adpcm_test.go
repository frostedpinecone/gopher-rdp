package adpcm

import (
	"math"
	"testing"
)

// TestSamplesPerBlock checks both header-only and packed block layouts.
func TestSamplesPerBlock(t *testing.T) {
	tests := []struct {
		name     string
		tag      uint16
		align    int
		channels int
		extra    []byte
		want     int
	}{
		{"mono IMA", TagIMA, 256, 1, nil, 505},
		{"stereo IMA", TagIMA, 16, 2, nil, 9},
		{"stereo IMA partial group", TagIMA, 15, 2, []byte{2, 0}, 0},
		{"padded IMA", TagIMA, 6, 1, []byte{3, 0}, 3},
		{"IMA header", TagIMA, 4, 1, nil, 1},
		{"short IMA header", TagIMA, 3, 1, nil, 0},
		{"zero count", TagIMA, 4, 1, []byte{0, 0}, 0},
		{"short count", TagIMA, 4, 1, []byte{1}, 0},
		{"mono MS", TagMS, 256, 1, nil, 500},
		{"stereo MS", TagMS, 512, 2, []byte{244, 1}, 500},
		{"MS header", TagMS, 14, 2, nil, 2},
		{"short MS header", TagMS, 13, 2, nil, 0},
		{"missing MS sample", TagMS, 7, 1, []byte{1, 0}, 0},
		{"oversized MS count", TagMS, 7, 1, []byte{3, 0}, 0},
		{"zero channels", TagIMA, 8, 0, nil, 0},
		{"three channels", TagMS, 64, 3, nil, 0},
		{"unknown codec", 1, 4, 1, nil, 0},
		{"oversized alignment", TagIMA, math.MaxUint16 + 1, 1, nil, 0},
	}
	for _, tt := range tests {
		if got := SamplesPerBlock(tt.tag, tt.align, tt.channels, tt.extra); got != tt.want {
			t.Errorf("%s got %d frames, want %d", tt.name, got, tt.want)
		}
	}
}

// TestMSDelta checks sustained clipping without predictor overflow.
func TestMSDelta(t *testing.T) {
	dec := MS{Coeff: Coefficients[0], Delta: math.MaxInt16}
	for i := range 24 {
		if got := dec.Decode(8); got != math.MinInt16 {
			t.Fatalf("sample %d decoded as %d, want minimum", i, got)
		}
	}
	if got := dec.Decode(7); got != math.MaxInt16 {
		t.Fatalf("positive residual after clipping decoded as %d", got)
	}
}
