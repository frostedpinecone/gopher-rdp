package zgfx

import (
	"encoding/binary"
	"testing"
)

// FuzzDecompress checks the segment limit, declared size and ring history.
func FuzzDecompress(f *testing.F) {
	f.Add([]byte{0xe0, 0x04, 1, 2})
	f.Add([]byte{0xe0, 0x24, 0x20, 0x80, 7})
	f.Add([]byte{0xe0, 0x24, 0x88, 0x7f, 0xf8, 0, 0, 6})
	f.Add([]byte{0xe1, 1, 0, 2, 0, 0, 0, 3, 0, 0, 0, 4, 10, 20})
	f.Add([]byte{0xe1, 1, 0, 3, 0, 0, 0, 3, 0, 0, 0, 4, 10, 20})
	f.Add([]byte{0xe0, 0x21, 0xff, 0})
	f.Fuzz(func(t *testing.T, src []byte) {
		var d Decompressor
		got, err := d.Decompress(nil, src)
		if err != nil {
			at := d.historyIdx
			if next, err := d.Decompress(got, []byte{0xe0, 0x24, 0x88, 0x40, 5}); err == nil || len(next) != 0 || d.historyIdx != at {
				t.Fatalf("used a failed stream: %x, %v, cursor %d", next, err, d.historyIdx)
			}
			return
		}
		if len(src) < 2 || len(got) > 64<<20 || d.historyIdx != len(got)%len(d.history) {
			t.Fatalf("decoded %d bytes, history cursor %d", len(got), d.historyIdx)
		}
		switch src[0] {
		case 0xe0:
			if src[1]&15 != 4 || len(got) > 65535 {
				t.Fatalf("segment header %#x decoded %d bytes", src[1], len(got))
			}
		case 0xe1:
			if len(src) < 7 || uint64(len(got)) != uint64(binary.LittleEndian.Uint32(src[3:])) {
				t.Fatalf("incorrect multipart size %d", len(got))
			}
		default:
			t.Fatalf("accepted descriptor %x", src[0])
		}
		for i := max(0, len(got)-len(d.history)); i < len(got); i++ {
			if got[i] != d.history[i%len(d.history)] {
				t.Fatalf("output byte %d differs from history", i)
			}
		}
	})
}
