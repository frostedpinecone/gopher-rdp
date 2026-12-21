package mppc

import (
	"bytes"
	"testing"
)

// FuzzDecompress checks MPPC window bounds and the returned packet.
func FuzzDecompress(f *testing.F) {
	f.Add([]byte{0xff, 0xff, 0x30}, byte(0x21))
	f.Add([]byte{'a', 0xf0, 0x7f, 0xf7, 0xff}, byte(0x20))
	f.Add([]byte{0xb3, 0xa0, 0x80}, byte(0x21))
	f.Add([]byte{'A', 'B', 'C', 0x80}, byte(0x60))
	f.Add([]byte("raw"), byte(0))
	f.Fuzz(func(t *testing.T, src []byte, flags byte) {
		var d Decompressor
		got, err := d.Decompress(src, flags)
		if err != nil {
			if got != nil || d.off != 0 {
				t.Fatalf("failed packet returned %d bytes, cursor %d", len(got), d.off)
			}
			match := []byte{0xf0, 0}
			if out, err := d.Decompress(match, 0x60); err == nil || out != nil {
				t.Fatalf("match after failed packet returned %x, %v", out, err)
			}
			if out, err := d.Decompress(match, 0xe0); err != nil || !bytes.Equal(out, []byte{0, 0, 0}) {
				t.Fatalf("match after flush returned %x, %v", out, err)
			}
			return
		}
		if flags&0x20 == 0 {
			if d.off != 0 || !bytes.Equal(got, src) {
				t.Fatal("uncompressed payload changed")
			}
			return
		}
		limit := 8192
		if flags&1 != 0 {
			limit = 65536
		}
		if flags&15 > 1 || len(got) > limit || d.off != len(got) || !bytes.Equal(got, d.hist[:d.off]) {
			t.Fatalf("type %x returned %d bytes, cursor %d", flags, len(got), d.off)
		}
	})
}
