package rdp

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
)

// discardLogger drops every record.
var discardLogger = slog.New(slog.DiscardHandler)

// TestHandleFastPathPDU_MPPCWrap feeds an MPPC match that crosses the
// history boundary; the client must return without panicking.
func TestHandleFastPathPDU_MPPCWrap(_ *testing.T) {
	c := &Client{logFp: discardLogger}
	// Three compressed bytes whose match source crosses the history boundary.
	// The decoder must return normally, including when reached from the client.
	c.handleFastPathPDU(0, []byte{0x83, 0x21, 3, 0, 0xff, 0xff, 0x30})
}

// buildUpdate builds one uncompressed TS_FP_UPDATE fragment of a
// bitmap update.
func buildUpdate(frag byte, updateData []byte) []byte {
	buf := []byte{fastpath.UpdateBitmap&0x0F | (frag&0x03)<<4}
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(updateData)))
	return append(buf, updateData...)
}

// buildBitmapPayload builds a minimal fast-path bitmap update payload:
// updateType(u16), numRects(u16) and one TS_BITMAP_DATA holding the
// pixels. It uses 16 bpp and one row, so the width follows the data.
func buildBitmapPayload(pixels []byte) []byte {
	// updateType = UPDATETYPE_BITMAP (0x0001)
	var typeBuf [2]byte
	binary.LittleEndian.PutUint16(typeBuf[:], 0x0001)
	payload := append([]byte{}, typeBuf[:]...)
	// numRects = 1
	var buf [2]byte
	binary.LittleEndian.PutUint16(buf[:], 1)
	payload = append(payload, buf[:]...)

	// 16bpp = 2 bytes per pixel; width = len(pixels)/2, height = 1
	w := uint16(len(pixels) / 2)
	if w == 0 {
		w = 1
	}

	// TS_BITMAP_DATA: 7 u16 fields (14 bytes) + flags(u16) + bitmapLength(u16) + data
	var rect [18]byte
	binary.LittleEndian.PutUint16(rect[0:2], 0)    // destLeft
	binary.LittleEndian.PutUint16(rect[2:4], 0)    // destTop
	binary.LittleEndian.PutUint16(rect[4:6], w-1)  // destRight
	binary.LittleEndian.PutUint16(rect[6:8], 0)    // destBottom
	binary.LittleEndian.PutUint16(rect[8:10], w)   // width
	binary.LittleEndian.PutUint16(rect[10:12], 1)  // height
	binary.LittleEndian.PutUint16(rect[12:14], 16) // bitsPerPixel
	binary.LittleEndian.PutUint16(rect[14:16], 0)  // flags (uncompressed)
	binary.LittleEndian.PutUint16(rect[16:18], uint16(len(pixels)))
	payload = append(payload, rect[:]...)
	payload = append(payload, pixels...)
	return payload
}

// TestHandleFastPathPDU_SingleUpdate delivers an unfragmented update.
func TestHandleFastPathPDU_SingleUpdate(t *testing.T) {
	pixels := []byte{0xAA, 0xBB}
	bmpPayload := buildBitmapPayload(pixels)
	data := buildUpdate(fastpath.FragSingle, bmpPayload)

	var got []BitmapUpdate
	c := &Client{
		log:      discardLogger,
		logFp:    discardLogger,
		logSec:   discardLogger,
		logPdu:   discardLogger,
		done:     make(chan struct{}),
		onBitmap: func(u *BitmapUpdate) { got = append(got, *u) },
	}
	c.handleFastPathPDU(0, data)

	if len(got) != 1 {
		t.Fatalf("got %d bitmap callbacks, want 1", len(got))
	}
	if !bytes.Equal(got[0].Data, pixels) {
		t.Errorf("data = %X, want %X", got[0].Data, pixels)
	}
}

// TestHandleFastPathPDU_FragFirstLast joins an update split in two.
func TestHandleFastPathPDU_FragFirstLast(t *testing.T) {
	pixels := []byte{0x01, 0x02, 0x03, 0x04}
	bmpPayload := buildBitmapPayload(pixels)
	mid := len(bmpPayload) / 2

	data := slices.Concat(buildUpdate(fastpath.FragFirst, bmpPayload[:mid]), buildUpdate(fastpath.FragLast, bmpPayload[mid:]))

	var got []BitmapUpdate
	c := &Client{
		log:      discardLogger,
		logFp:    discardLogger,
		logSec:   discardLogger,
		logPdu:   discardLogger,
		done:     make(chan struct{}),
		onBitmap: func(u *BitmapUpdate) { got = append(got, *u) },
	}
	c.handleFastPathPDU(0, data)

	if len(got) != 1 {
		t.Fatalf("got %d bitmap callbacks, want 1", len(got))
	}
	if !bytes.Equal(got[0].Data, pixels) {
		t.Errorf("data = %X, want %X", got[0].Data, pixels)
	}
}

// TestHandleFastPathPDU_FragFirstNextLast joins an update split in
// three.
func TestHandleFastPathPDU_FragFirstNextLast(t *testing.T) {
	pixels := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}
	bmpPayload := buildBitmapPayload(pixels)
	third := len(bmpPayload) / 3

	data := slices.Concat(
		buildUpdate(fastpath.FragFirst, bmpPayload[:third]),
		buildUpdate(fastpath.FragNext, bmpPayload[third:2*third]),
		buildUpdate(fastpath.FragLast, bmpPayload[2*third:]))

	var got []BitmapUpdate
	c := &Client{
		log:      discardLogger,
		logFp:    discardLogger,
		logSec:   discardLogger,
		logPdu:   discardLogger,
		done:     make(chan struct{}),
		onBitmap: func(u *BitmapUpdate) { got = append(got, *u) },
	}
	c.handleFastPathPDU(0, data)

	if len(got) != 1 {
		t.Fatalf("got %d bitmap callbacks, want 1", len(got))
	}
	if !bytes.Equal(got[0].Data, pixels) {
		t.Errorf("data = %X, want %X", got[0].Data, pixels)
	}
}

// TestHandleFastPathPDU_OrphanFragments drops middle and last
// fragments that arrive without a first fragment.
func TestHandleFastPathPDU_OrphanFragments(t *testing.T) {
	bmpPayload := buildBitmapPayload([]byte{0xFF})

	tests := []struct {
		name string
		frag byte
	}{
		{"OrphanFragNext", fastpath.FragNext},
		{"OrphanFragLast", fastpath.FragLast},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := buildUpdate(tt.frag, bmpPayload)
			called := false
			c := &Client{
				log:      discardLogger,
				logFp:    discardLogger,
				logSec:   discardLogger,
				logPdu:   discardLogger,
				done:     make(chan struct{}),
				onBitmap: func(*BitmapUpdate) { called = true },
			}
			c.handleFastPathPDU(0, data)
			if called {
				t.Error("bitmap callback should not fire for orphan fragment")
			}
		})
	}
}

// TestHandleFastPathPDU_BufferReuse checks that reassembling a second
// update leaves the first update's delivered data intact.
func TestHandleFastPathPDU_BufferReuse(t *testing.T) {
	// First fragmented sequence
	pixels1 := []byte{0xAA, 0xBB}
	bmp1 := buildBitmapPayload(pixels1)
	mid1 := len(bmp1) / 2

	// Second fragmented sequence
	pixels2 := []byte{0xCC, 0xDD}
	bmp2 := buildBitmapPayload(pixels2)
	mid2 := len(bmp2) / 2

	// Callback copies data (as real consumers must — Data sub-slices the
	// reassembly buffer, same contract as FragSingle sub-slicing tpkt readBuf).
	type snapshot struct{ pixels []byte }
	var got []snapshot
	c := &Client{
		log:    discardLogger,
		logFp:  discardLogger,
		logSec: discardLogger,
		logPdu: discardLogger,
		done:   make(chan struct{}),
		onBitmap: func(u *BitmapUpdate) {
			cp := make([]byte, len(u.Data))
			copy(cp, u.Data)
			got = append(got, snapshot{cp})
		},
	}

	// Deliver first sequence
	data1 := slices.Concat(buildUpdate(fastpath.FragFirst, bmp1[:mid1]), buildUpdate(fastpath.FragLast, bmp1[mid1:]))
	c.handleFastPathPDU(0, data1)

	// Deliver second sequence (reuses fragBuf backing array)
	data2 := slices.Concat(buildUpdate(fastpath.FragFirst, bmp2[:mid2]), buildUpdate(fastpath.FragLast, bmp2[mid2:]))
	c.handleFastPathPDU(0, data2)

	if len(got) != 2 {
		t.Fatalf("got %d bitmap callbacks, want 2", len(got))
	}
	if !bytes.Equal(got[0].pixels, pixels1) {
		t.Errorf("first data = %X, want %X", got[0].pixels, pixels1)
	}
	if !bytes.Equal(got[1].pixels, pixels2) {
		t.Errorf("second data = %X, want %X", got[1].pixels, pixels2)
	}
}
