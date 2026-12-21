package rdp

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"strconv"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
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

// bulkBitmap builds a fast-path bitmap entry with an explicit flags byte.
func bulkBitmap(frag, flags byte, data []byte) []byte {
	header := []byte{0x81 | frag<<4, flags}
	header = binary.LittleEndian.AppendUint16(header, uint16(len(data)))
	return append(header, data...)
}

// bulkClient records the pixels before the next update can reuse the buffer.
func bulkClient(frames *[][]byte) *Client {
	c := &Client{logFp: discardLogger, logPdu: discardLogger}
	c.OnBitmap(func(u *BitmapUpdate) { *frames = append(*frames, bytes.Clone(u.Data)) })
	return c
}

// TestFastPathCompressedBitmap requires one delivery of the expanded pixels.
func TestFastPathCompressedBitmap(t *testing.T) {
	var frames [][]byte
	c := bulkClient(&frames)
	want := []byte{1, 2, 3, 1, 2, 3}
	plain := rdptest.BitmapPayload(0, 0, want)
	// Low literals followed by an RDP 4.0 match of length and distance 3.
	body := append(bytes.Clone(plain[:len(plain)-3]), 0xf0, 0xc0)
	c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x60, body))
	if len(frames) != 1 || !bytes.Equal(frames[0], want) {
		t.Fatalf("compressed bitmap delivered %x, want one frame of %x", frames, want)
	}
}

// TestBulkHistoryAcrossPaths reads a fast-path match after a raw slow-path
// bitmap. A flush must erase the previous pixels without storing the raw ones.
func TestBulkHistoryAcrossPaths(t *testing.T) {
	first, raw := []byte{1, 2, 3, 4}, []byte{5, 6, 7, 8}
	seed := rdptest.BitmapPayload(0, 0, first)
	// At offset 22 in the next bitmap, go back one bitmap (26 bytes).
	match := append(bytes.Clone(seed[:22]), 0xf6, 0xa0)
	for _, tc := range []struct {
		flags byte
		want  []byte
	}{
		{0, first},
		{0x80, []byte{0, 0, 0, 0}},
	} {
		var frames [][]byte
		c := bulkClient(&frames)
		c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x60, seed))
		middle := rdptest.SharePDU(pdu.PDUType2Update, tc.flags, rdptest.BitmapPayload(0, 0, raw))
		if err := c.handleSlowPathPDU(middle); err != nil {
			t.Fatal(err)
		}
		c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x20, match))
		if want := [][]byte{first, raw, tc.want}; !slices.EqualFunc(frames, want, bytes.Equal) {
			t.Errorf("slow-path flags %#x delivered %x, want %x", tc.flags, frames, want)
		}
	}
}

// TestBulkRawFlush checks that the raw packet also resets the write cursor.
func TestBulkRawFlush(t *testing.T) {
	var c Client
	for i, packet := range []struct {
		flags byte
		data  []byte
	}{
		{0x60, bytes.Repeat([]byte{'a'}, 4097)},
		{0x80, []byte("raw")},
		{0x20, bytes.Repeat([]byte{'b'}, 4097)},
	} {
		got, ok := c.bulkDecompress(discardLogger, packet.data, packet.flags)
		if !ok || !bytes.Equal(got, packet.data) {
			t.Fatalf("packet %d returned %d bytes, ok=%t, want %d", i, len(got), ok, len(packet.data))
		}
	}
}

// TestBulkRejectedBitmap checks that a failed fast-path overwrite cannot
// supply pixels to the slow path. A fresh compressed bitmap resumes drawing.
func TestBulkRejectedBitmap(t *testing.T) {
	first, second := []byte{1, 2, 3, 4}, []byte{5, 6, 7, 8}
	seed := rdptest.BitmapPayload(0, 0, first)
	// At the front, match four bytes at the current position in history.
	match := append(bytes.Clone(seed[:22]), 0xf0, 0x20)
	for _, broken := range []bool{false, true} {
		var frames [][]byte
		c := bulkClient(&frames)
		c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x60, seed))
		change := rdptest.BitmapPayload(0, 0, second)
		want := [][]byte{first, second, second, first}
		if broken {
			change = append(change, 0x80) // incomplete high literal
			want = [][]byte{first, first}
		}
		c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x60, change))
		slow := rdptest.SharePDU(pdu.PDUType2Update, 0x60, match)
		binary.LittleEndian.PutUint16(slow[12:], uint16(18+len(seed)))
		if err := c.handleSlowPathPDU(slow); err != nil {
			t.Fatal(err)
		}
		c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0xe0, seed))
		if !slices.EqualFunc(frames, want, bytes.Equal) {
			t.Errorf("broken=%t delivered %x, want %x", broken, frames, want)
		}
	}
}

// TestFastPathInterruptedBitmap never joins a stale prefix to a later tail.
func TestFastPathInterruptedBitmap(t *testing.T) {
	pixels := []byte{1, 2, 3, 4}
	bitmap := rdptest.BitmapPayload(0, 0, pixels)
	first := buildUpdate(fastpath.FragFirst, bitmap[:22])
	last := buildUpdate(fastpath.FragLast, pixels)
	for _, tc := range []struct {
		name string
		bad  []byte
	}{
		{"first", bulkBitmap(fastpath.FragFirst, 0x60, []byte{0x80})},
		{"middle", bulkBitmap(fastpath.FragNext, 0x60, []byte{0x80})},
		{"last", bulkBitmap(fastpath.FragLast, 0x60, []byte{0x80})},
		{"unsupported", bulkBitmap(fastpath.FragNext, 0x22, []byte{1})},
		{"truncated", []byte{0x31, 1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames [][]byte
			c := bulkClient(&frames)
			c.handleFastPathPDU(0, first)
			if !bytes.Equal(c.fragBuf, bitmap[:22]) {
				t.Fatal("missing initial bitmap fragment")
			}
			c.handleFastPathPDU(0, tc.bad)
			c.handleFastPathPDU(0, last)
			if len(frames) != 0 {
				t.Errorf("interrupted bitmap delivered %x", frames)
			}
			// A compressed successor without a flush still depends on the
			// missing packet. A complete raw successor can draw immediately.
			c.handleFastPathPDU(0, bulkBitmap(fastpath.FragSingle, 0x60, bitmap))
			if len(frames) != 0 {
				t.Fatalf("received pixels before recovery: %x", frames)
			}
			c.handleFastPathPDU(0, slices.Concat(first, last))
			if len(frames) != 1 || !bytes.Equal(frames[0], pixels) {
				t.Errorf("after complete successor got %x, want one frame of %x", frames, pixels)
			}
		})
	}
}

// buildUpdate builds one uncompressed TS_FP_UPDATE fragment of a
// bitmap update.
func buildUpdate(frag byte, updateData []byte) []byte {
	buf := []byte{fastpath.UpdateBitmap&0x0F | (frag&0x03)<<4}
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(updateData)))
	return append(buf, updateData...)
}

// TestHandleFastPathPDU_SingleUpdate delivers an unfragmented update.
func TestHandleFastPathPDU_SingleUpdate(t *testing.T) {
	pixels := []byte{0xAA, 0xBB}
	bmpPayload := rdptest.BitmapPayload(0, 0, pixels)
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
	bmpPayload := rdptest.BitmapPayload(0, 0, pixels)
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
	bmpPayload := rdptest.BitmapPayload(0, 0, pixels)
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
	bmpPayload := rdptest.BitmapPayload(0, 0, []byte{0xFF})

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
	bmp1 := rdptest.BitmapPayload(0, 0, pixels1)
	mid1 := len(bmp1) / 2

	// Second fragmented sequence
	pixels2 := []byte{0xCC, 0xDD}
	bmp2 := rdptest.BitmapPayload(0, 0, pixels2)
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

// TestFastPathPaint checks that a fast-path packet makes one paint
// around all its updates, in order, although the bitmap and order
// handlers inside it bracket their own, and that a slow-path update
// still makes a paint of its own. Once OnBeginPaint is cleared, no
// OnEndPaint comes without its begin: a viewer unlocks there.
func TestFastPathPaint(t *testing.T) {
	c := newDrawFixture(t, 8, 8).c
	c.logFp = discardLogger
	var events []string
	c.OnBeginPaint(func() { events = append(events, "begin") })
	c.OnBitmap(func(u *BitmapUpdate) { events = append(events, "x="+strconv.Itoa(u.X)) })
	c.OnEndPaint(func() { events = append(events, "end") })

	bitmap := func(x uint16) []byte {
		return buildUpdate(fastpath.FragSingle, rdptest.BitmapPayload(x, 0, []byte{1, 2}))
	}
	// One OpaqueRect: standard, type change, seven fields, then the
	// 2×1 rectangle at x=4 and its colour.
	rect := []byte{1, 0, 0x09, orders.OrderOpaqueRect, 0x7f, 4, 0, 0, 0, 2, 0, 1, 0, 0x10, 0x20, 0x30}
	order := binary.LittleEndian.AppendUint16([]byte{fastpath.UpdateOrders}, uint16(len(rect)))
	order = append(order, rect...)

	for _, step := range []struct {
		name string
		run  func()
		want []string
	}{
		{"two bitmaps", func() { c.handleFastPathPDU(0, slices.Concat(bitmap(0), bitmap(1))) }, []string{"begin", "x=0", "x=1", "end"}},
		{"order and bitmap", func() { c.handleFastPathPDU(0, slices.Concat(order, bitmap(2))) }, []string{"begin", "x=4", "x=2", "end"}},
		{"next packet", func() { c.handleFastPathPDU(0, bitmap(3)) }, []string{"begin", "x=3", "end"}},
		{"slow path", func() { c.handleUpdatePDU(rdptest.BitmapPayload(5, 0, []byte{1, 2})) }, []string{"begin", "x=5", "end"}},
		{"without begin", func() { c.OnBeginPaint(nil); c.handleFastPathPDU(0, bitmap(6)) }, []string{"x=6"}},
	} {
		events = nil
		step.run()
		if !slices.Equal(events, step.want) {
			t.Errorf("%s: got %v, want %v", step.name, events, step.want)
		}
	}
}

// TestPaintReplacedDuringBatch replaces or clears the paint callbacks
// while a batch draws: from the bitmap of a slow-path update, with
// OnPaint or with the two setters, from the first bitmap of a
// fast-path packet whose updates nest, and from the begin callback
// itself. The open batch ends once, with the end callback set with its
// begin, and the next batch uses the replacements.
func TestPaintReplacedDuringBatch(t *testing.T) {
	bitmap := func(x uint16) []byte {
		return buildUpdate(fastpath.FragSingle, rdptest.BitmapPayload(x, 0, []byte{1, 2}))
	}
	slowPath := func(c *Client) { c.handleUpdatePDU(rdptest.BitmapPayload(0, 0, []byte{1, 2})) }
	fastPath := func(c *Client) { c.handleFastPathPDU(0, slices.Concat(bitmap(0), bitmap(1))) }
	one, two := []string{"x=0"}, []string{"x=0", "x=1"}
	for _, tc := range []struct {
		name      string
		batch     func(*Client)
		bitmaps   []string // what the batch draws
		fromBegin bool     // replace in the begin callback, not at the first bitmap
		together  bool     // replace with OnPaint, not the two setters
		clear     bool     // set no callbacks instead of the second pair
	}{
		{name: "slow path", batch: slowPath, bitmaps: one, together: true},
		{name: "slow path with setters", batch: slowPath, bitmaps: one},
		{name: "nested fast path", batch: fastPath, bitmaps: two, together: true},
		{name: "from the begin callback", batch: fastPath, bitmaps: two, fromBegin: true, together: true},
		{name: "cleared", batch: fastPath, bitmaps: two, together: true, clear: true},
		{name: "cleared with setters", batch: fastPath, bitmaps: two, clear: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newDrawFixture(t, 8, 8).c
			c.logFp = discardLogger
			var events []string
			replaced := false
			replace := func() {
				if replaced {
					return
				}
				replaced = true
				var begin, end func()
				if !tc.clear {
					begin = func() { events = append(events, "second begin") }
					end = func() { events = append(events, "second end") }
				}
				if tc.together {
					c.OnPaint(begin, end)
				} else {
					c.OnBeginPaint(begin)
					c.OnEndPaint(end)
				}
			}
			c.OnPaint(func() {
				events = append(events, "first begin")
				if tc.fromBegin {
					replace()
				}
			}, func() { events = append(events, "first end") })
			c.OnBitmap(func(u *BitmapUpdate) {
				events = append(events, "x="+strconv.Itoa(u.X))
				if !tc.fromBegin {
					replace()
				}
			})
			tc.batch(c)
			first := events
			events = nil
			tc.batch(c)
			if want := slices.Concat([]string{"first begin"}, tc.bitmaps, []string{"first end"}); !slices.Equal(first, want) {
				t.Errorf("batch while replacing: %v, want %v", first, want)
			}
			want := tc.bitmaps
			if !tc.clear {
				want = slices.Concat([]string{"second begin"}, tc.bitmaps, []string{"second end"})
			}
			if !slices.Equal(events, want) {
				t.Errorf("next batch: %v, want %v", events, want)
			}
		})
	}
}
