package pointer

import (
	"slices"
	"testing"
)

// FuzzDecodePointer feeds arbitrary bytes to the three color pointer
// decoders. None may panic or exhaust memory, and a decoded pointer
// must be within its size limit, have RGBA data for every pixel and
// keep its hot spot inside it.
func FuzzDecodePointer(f *testing.F) {
	f.Add(encodeColor(2, 2, make([]byte, 12), []byte{0x80, 0, 0x40, 0}))
	f.Add(slices.Concat([]byte{32, 0}, encodeColor(3, 1, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, []byte{0xA0, 0})))
	f.Add(slices.Concat([]byte{1, 0}, encodeColor(9, 2, []byte{0xFF, 0x80, 0, 0}, []byte{0x55, 0x80, 0, 0})))
	f.Add(encodeLarge(1, 1, 2, 4, []byte{0, 0xFF, 0, 0xFF, 0, 0}))
	decoders := []struct {
		name   string
		limit  uint16
		decode func(buf, data []byte) (Update, []byte, error)
	}{
		{"color", maxPointerSize, decodeColor},
		{"new", maxPointerSize, decodeNew},
		{"large", maxLargePointerSize, decodeLarge},
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, d := range decoders {
			pu, _, err := d.decode(nil, data)
			if err != nil {
				continue
			}
			if pu.Width > d.limit || pu.Height > d.limit || len(pu.Data) != int(pu.Width)*int(pu.Height)*4 {
				t.Fatalf("%s: %dx%d pointer with %d bytes", d.name, pu.Width, pu.Height, len(pu.Data))
			}
			if (pu.Width > 0 && pu.HotSpotX >= pu.Width) || (pu.Height > 0 && pu.HotSpotY >= pu.Height) {
				t.Fatalf("%s: hot spot (%d, %d) outside %dx%d", d.name, pu.HotSpotX, pu.HotSpotY, pu.Width, pu.Height)
			}
		}
	})
}
