package caps

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/nscodec"
)

// TestEncodeCapSetHeader checks each standalone set type and size.
func TestEncodeCapSetHeader(t *testing.T) {
	tests := []struct {
		name     string
		encoder  func() []byte
		wantType uint16
		wantLen  int // total length including 4-byte header
	}{
		{"General", EncodeGeneral, TypeGeneral, 24},
		{"Bitmap", func() []byte { return EncodeBitmap(1024, 768, 24) }, TypeBitmap, 28},
		{"Order", EncodeOrder, TypeOrder, 88},
		{"BitmapCacheV2", EncodeBitmapCacheV2, TypeBitmapCacheV2, 40},
		{"Pointer", EncodePointer, TypePointer, 10},
		{"Input", EncodeInput, TypeInput, 88},
		{"Brush", EncodeBrush, TypeBrush, 8},
		{"GlyphCache", EncodeGlyphCache, TypeGlyphCache, 52},
		{"OffscreenBitmapCache", EncodeOffscreenBitmapCache, TypeOffscreenBitmapCache, 12},
		{"VirtualChannel", EncodeVirtualChannel, TypeVirtualChannel, 8},
		{"Sound", EncodeSound, TypeSound, 8},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := tt.encoder()
			if len(data) != tt.wantLen {
				t.Fatalf("length = %d, want %d", len(data), tt.wantLen)
			}

			gotType := binary.LittleEndian.Uint16(data[0:2])
			if gotType != tt.wantType {
				t.Errorf("type = 0x%04X, want 0x%04X", gotType, tt.wantType)
			}

			gotLen := binary.LittleEndian.Uint16(data[2:4])
			if int(gotLen) != tt.wantLen {
				t.Errorf("encoded length = %d, want %d", gotLen, tt.wantLen)
			}
		})
	}
}

// TestEncodeGeneralExtraFlags checks the general feature mask.
func TestEncodeGeneralExtraFlags(t *testing.T) {
	data := EncodeGeneral()
	// extraFlags is at payload offset 10 (header=4, so byte offset 14)
	flags := binary.LittleEndian.Uint16(data[14:16])
	if flags != 0x040D {
		t.Errorf("extraFlags = 0x%04X, want 0x040D", flags)
	}
}

// TestEncodeBitmapFields checks dimensions, depth and drawing flags.
func TestEncodeBitmapFields(t *testing.T) {
	data := EncodeBitmap(1920, 1080, 32)
	// preferredBitsPerPixel at payload[0] = data[4]
	depth := binary.LittleEndian.Uint16(data[4:6])
	if depth != 32 {
		t.Errorf("depth = %d, want 32", depth)
	}
	width := binary.LittleEndian.Uint16(data[12:14])
	if width != 1920 {
		t.Errorf("width = %d, want 1920", width)
	}
	height := binary.LittleEndian.Uint16(data[14:16])
	if height != 1080 {
		t.Errorf("height = %d, want 1080", height)
	}
	// bitmapCompressionFlag at payload[16] = data[20]
	comp := binary.LittleEndian.Uint16(data[20:22])
	if comp != 1 {
		t.Errorf("bitmapCompressionFlag = %d, want 1", comp)
	}
	// multipleRectangleSupport at payload[20] = data[24]
	multi := binary.LittleEndian.Uint16(data[24:26])
	if multi != 1 {
		t.Errorf("multipleRectangleSupport = %d, want 1", multi)
	}
	// drawingFlags at payload[22] = data[26] — 0 (MS-RDPBCGR 2.2.7.1.2)
	if data[26] != 0x00 {
		t.Errorf("drawingFlags = 0x%02X, want 0x00", data[26])
	}
}

// TestEncodeOrderFlags checks drawing order negotiation flags.
func TestEncodeOrderFlags(t *testing.T) {
	data := EncodeOrder()
	// orderFlags at payload[30] = data[34]
	flags := binary.LittleEndian.Uint16(data[34:36])
	if flags != 0x002A {
		t.Errorf("orderFlags = 0x%04X, want 0x002A", flags)
	}
}

// TestEncodeOrderGlyphSupport checks the advertised drawing orders.
func TestEncodeOrderGlyphSupport(t *testing.T) {
	data := EncodeOrder()
	// orderSupport[32] starts at payload offset 32 = data[36]
	wantSet := []struct {
		idx  int
		name string
	}{
		{0x00, "DstBlt"}, {0x01, "PatBlt"}, {0x02, "ScrBlt"},
		{0x03, "MemBlt"}, {0x04, "Mem3Blt"}, {0x08, "LineTo"},
		{0x0A, "OpaqueRect"}, {0x0B, "SaveBitmap"},
		{0x13, "FastIndex"}, {0x14, "PolygonSC"}, {0x15, "PolygonCB"},
		{0x16, "Polyline"}, {0x18, "FastGlyph"},
		{0x19, "EllipseSC"}, {0x1A, "EllipseCB"}, {0x1B, "GlyphIndex"},
	}
	for _, tc := range wantSet {
		if data[36+tc.idx] != 1 {
			t.Errorf("orderSupport[0x%02X] (%s) = %d, want 1", tc.idx, tc.name, data[36+tc.idx])
		}
	}
}

// TestEncodeBrushColorSupport checks the color brush level.
func TestEncodeBrushColorSupport(t *testing.T) {
	data := EncodeBrush()
	brushSupport := binary.LittleEndian.Uint32(data[4:8])
	if brushSupport != 1 {
		t.Errorf("brushSupportLevel = %d, want 1 (BRUSH_COLOR_8x8)", brushSupport)
	}
}

// TestEncodeGlyphCacheConfig checks cell sizes and fragment storage.
func TestEncodeGlyphCacheConfig(t *testing.T) {
	data := EncodeGlyphCache()
	// 10 caches starting at payload offset 0 = data[4]
	// Cache 0: 254 entries, 4 bytes
	entries0 := binary.LittleEndian.Uint16(data[4:6])
	cellSize0 := binary.LittleEndian.Uint16(data[6:8])
	if entries0 != 254 || cellSize0 != 4 {
		t.Errorf("cache 0: entries=%d cellSize=%d, want 254/4", entries0, cellSize0)
	}
	// Cache 9: 64 entries, 2048 bytes (offset 4 + 9*4 = 40)
	entries9 := binary.LittleEndian.Uint16(data[40:42])
	cellSize9 := binary.LittleEndian.Uint16(data[42:44])
	if entries9 != 64 || cellSize9 != 2048 {
		t.Errorf("cache 9: entries=%d cellSize=%d, want 64/2048", entries9, cellSize9)
	}
	// Fragment cache at offset 4 + 10*4 = 44: 256 entries, 256 bytes
	fragEntries := binary.LittleEndian.Uint16(data[44:46])
	fragSize := binary.LittleEndian.Uint16(data[46:48])
	if fragEntries != 256 || fragSize != 256 {
		t.Errorf("frag cache: entries=%d size=%d, want 256/256", fragEntries, fragSize)
	}
	// GlyphSupportLevel at offset 4 + 11*4 = 48
	glyphLevel := binary.LittleEndian.Uint16(data[48:50])
	if glyphLevel != 0x0002 {
		t.Errorf("GlyphSupportLevel = 0x%04X, want 0x0002", glyphLevel)
	}
}

// TestEncodePointerFields checks color support and both cache sizes.
func TestEncodePointerFields(t *testing.T) {
	data := EncodePointer()
	colorFlag := binary.LittleEndian.Uint16(data[4:6])
	if colorFlag != 1 {
		t.Errorf("colorPointerFlag = %d, want 1", colorFlag)
	}
	cacheSize := binary.LittleEndian.Uint16(data[6:8])
	if cacheSize != 20 {
		t.Errorf("colorPointerCacheSize = %d, want 20", cacheSize)
	}
	ptrCache := binary.LittleEndian.Uint16(data[8:10])
	if ptrCache != 20 {
		t.Errorf("pointerCacheSize = %d, want 20", ptrCache)
	}
}

// TestEncodeInputFlags checks keyboard type, layout and input flags.
func TestEncodeInputFlags(t *testing.T) {
	data := EncodeInput()
	flags := binary.LittleEndian.Uint16(data[4:6])
	// scancodes (0x0001), mousex (0x0004), fast-path input (0x0008),
	// unicode (0x0010), fast-path input 2 (0x0020) and hwheel (0x0100).
	if flags != 0x013D {
		t.Errorf("inputFlags = 0x%04X, want 0x013D", flags)
	}
	kbLayout := binary.LittleEndian.Uint32(data[8:12])
	if kbLayout != 0x409 {
		t.Errorf("keyboardLayout = 0x%X, want 0x409", kbLayout)
	}
	kbType := binary.LittleEndian.Uint32(data[12:16])
	if kbType != 4 {
		t.Errorf("keyboardType = %d, want 4", kbType)
	}
	kbFunc := binary.LittleEndian.Uint32(data[20:24])
	if kbFunc != 12 {
		t.Errorf("keyboardFunctionKey = %d, want 12", kbFunc)
	}
}

// TestEncodeSoundFlags checks system beep support.
func TestEncodeSoundFlags(t *testing.T) {
	data := EncodeSound()
	flags := binary.LittleEndian.Uint16(data[4:6])
	if flags != 1 {
		t.Errorf("soundFlags = %d, want 1", flags)
	}
}

// TestEncodeVirtualChannelFlags checks the compression mode.
func TestEncodeVirtualChannelFlags(t *testing.T) {
	data := EncodeVirtualChannel()
	flags := binary.LittleEndian.Uint32(data[4:8])
	if flags != 1 {
		t.Errorf("virtualChannel flags = %d, want 1", flags)
	}
}

// TestBuildConfirmCapabilities checks all 22 sets together.
func TestBuildConfirmCapabilities(t *testing.T) {
	// Server advertises all cap types — all conditional caps should be echoed.
	var allCaps uint32 = 0xFFFFFFFF
	data, count := BuildConfirmCapabilities(1024, 768, 24, true, allCaps, true)
	if count != 22 {
		t.Fatalf("count = %d, want 22", count)
	}

	// Parse them back to verify all types are present
	sets, err := DecodeCapabilitySets(slog.Default(), data, count)
	if err != nil {
		t.Fatalf("DecodeCapabilitySets: %v", err)
	}
	if len(sets) != 22 {
		t.Fatalf("decoded %d sets, want 22", len(sets))
	}

	wantTypes := map[uint16]bool{
		TypeGeneral: true, TypeBitmap: true, TypeOrder: true,
		TypeBitmapCacheV2: true, TypePointer: true, TypeInput: true,
		TypeBrush: true, TypeGlyphCache: true, TypeOffscreenBitmapCache: true,
		TypeVirtualChannel: true, TypeSound: true,
		TypeControl: true, TypeActivation: true, TypeShare: true,
		TypeColorCache: true, TypeFont: true, TypeMultifragUpdate: true,
		TypeLargePointer: true, TypeCompDesk: true, TypeSurfaceCommands: true,
		TypeBitmapCodecs: true, TypeFrameAcknowledge: true,
	}
	for _, s := range sets {
		if !wantTypes[s.Type] {
			t.Errorf("unexpected capability type 0x%04X", s.Type)
		}
		delete(wantTypes, s.Type)
	}
	for typ := range wantTypes {
		t.Errorf("missing capability type 0x%04X", typ)
	}
}

// TestBuildConfirmCapabilitiesNoGFX excludes graphics pipeline sets.
func TestBuildConfirmCapabilitiesNoGFX(t *testing.T) {
	// Server advertises all caps, but gfx=false — GFX caps should be absent.
	var allCaps uint32 = 0xFFFFFFFF
	data, count := BuildConfirmCapabilities(1024, 768, 24, false, allCaps, true)
	if count != 19 {
		t.Fatalf("count = %d, want 19", count)
	}

	sets, err := DecodeCapabilitySets(slog.Default(), data, count)
	if err != nil {
		t.Fatalf("DecodeCapabilitySets: %v", err)
	}
	if len(sets) != 19 {
		t.Fatalf("decoded %d sets, want 19", len(sets))
	}

	// GFX-specific caps should be absent
	for _, s := range sets {
		switch s.Type {
		case TypeSurfaceCommands, TypeBitmapCodecs, TypeFrameAcknowledge:
			t.Errorf("unexpected GFX capability type 0x%04X when gfx=false", s.Type)
		}
	}
}

// TestBuildConfirmCapabilitiesConditional checks a base-only offer.
func TestBuildConfirmCapabilitiesConditional(t *testing.T) {
	// Server doesn't advertise any conditional caps — 15 base caps only.
	data, count := BuildConfirmCapabilities(1024, 768, 24, true, 0, true)
	if count != 15 {
		t.Fatalf("count = %d, want 15", count)
	}

	sets, err := DecodeCapabilitySets(slog.Default(), data, count)
	if err != nil {
		t.Fatalf("DecodeCapabilitySets: %v", err)
	}

	// None of the conditional caps should be present
	for _, s := range sets {
		switch s.Type {
		case TypeMultifragUpdate, TypeLargePointer, TypeCompDesk,
			TypeOffscreenBitmapCache, TypeSurfaceCommands,
			TypeBitmapCodecs, TypeFrameAcknowledge:
			t.Errorf("unexpected conditional cap type 0x%04X when server didn't advertise", s.Type)
		}
	}
}

// TestSingleCapability checks each optional server bit in isolation.
func TestSingleCapability(t *testing.T) {
	base, count := BuildConfirmCapabilities(800, 600, 16, true, 0, false)
	if count != 15 || len(base) != 402 {
		t.Fatalf("base has %d sets in %d bytes", count, len(base))
	}
	for _, tc := range []struct {
		typ  uint16
		size int
	}{
		{0x1a, 8}, {0x1b, 6}, {0x19, 6}, {0x12, 12},
		{0x1c, 12}, {0x1d, 50}, {0x1e, 8},
	} {
		data, n := BuildConfirmCapabilities(800, 600, 16, true, 1<<tc.typ, false)
		if n != 16 || len(data) != len(base)+tc.size || !bytes.HasPrefix(data, base) {
			t.Errorf("type %#x: got %d sets in %d bytes, want base plus %d bytes", tc.typ, n, len(data), tc.size)
			continue
		}
		extra := data[len(base):]
		if binary.LittleEndian.Uint16(extra) != tc.typ || int(binary.LittleEndian.Uint16(extra[2:])) != tc.size {
			t.Errorf("type %#x: unexpected capability header %x", tc.typ, extra[:4])
		}
	}
}

// TestDecodeCapabilitySetsRoundTrip checks byte-for-byte reconstruction.
func TestDecodeCapabilitySetsRoundTrip(t *testing.T) {
	data, count := BuildConfirmCapabilities(800, 600, 16, true, 0xFFFFFFFF, true)
	sets, err := DecodeCapabilitySets(slog.Default(), data, count)
	if err != nil {
		t.Fatalf("DecodeCapabilitySets: %v", err)
	}

	// Re-encode and compare
	rebuilt := make([]byte, 0, len(data))
	for _, s := range sets {
		capLen := 4 + len(s.Payload)
		var hdr [4]byte
		binary.LittleEndian.PutUint16(hdr[0:2], s.Type)
		binary.LittleEndian.PutUint16(hdr[2:4], uint16(capLen))
		rebuilt = append(rebuilt, hdr[:]...)
		rebuilt = append(rebuilt, s.Payload...)
	}
	if len(rebuilt) != len(data) {
		t.Fatalf("round-trip length %d != original %d", len(rebuilt), len(data))
	}
	for i := range data {
		if rebuilt[i] != data[i] {
			t.Fatalf("round-trip mismatch at byte %d: got 0x%02X, want 0x%02X", i, rebuilt[i], data[i])
		}
	}
}

// TestEncodeBitmapCodecs checks the whole list: NSCodec and the entry
// that servers must ignore.
func TestEncodeBitmapCodecs(t *testing.T) {
	want := slices.Concat(
		[]byte{0x1D, 0, 50, 0, 2}, // type, length, count
		nscodec.CodecGUID[:],
		[]byte{1, 3, 0, 1, 1, 3}, // ID, length, dynamic fidelity, subsampling, color loss level
		[]byte{0xA6, 0x51, 0x43, 0x9C, 0x35, 0x35, 0xAE, 0x42, 0x91, 0x0C, 0xCD, 0xFC, 0xE5, 0x76, 0x0B, 0x58},
		[]byte{0, 4, 0, 0, 0, 0, 0}, // ID, length, properties
	)
	if got := EncodeBitmapCodecs(); !bytes.Equal(got, want) {
		t.Errorf("codec list %x, want %x", got, want)
	}
}

// TestDecodeCapabilitySetsPartial ignores a truncated first set.
func TestDecodeCapabilitySetsPartial(t *testing.T) {
	// Truncated data — should parse what it can
	data, _ := BuildConfirmCapabilities(1024, 768, 24, true, 0xFFFFFFFF, true)
	sets, err := DecodeCapabilitySets(slog.Default(), data[:10], 11)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(sets) != 0 {
		t.Errorf("expected 0 parsed sets from truncated data, got %d", len(sets))
	}
}
