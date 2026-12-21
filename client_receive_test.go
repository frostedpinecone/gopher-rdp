package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// Flags of a static virtual channel chunk (MS-RDPBCGR 2.2.6.1.1).
const (
	chunkFirst = 1
	chunkLast  = 2
)

// channelChunk builds a CHANNEL_PDU_HEADER and its data.
func channelChunk(total, flags uint32, data string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, total)
	b = binary.LittleEndian.AppendUint32(b, flags)
	return append(b, data...)
}

// channelClient maps channels 1004 to 1009 to one handler and records
// each message delivered to it.
func channelClient() (*Client, *[]string) {
	c := &Client{log: discardLogger, channelMap: map[uint16]string{}}
	var got []string
	for id := uint16(1004); id < 1010; id++ {
		c.channelMap[id] = "test"
	}
	c.registerChannelHandler("test", func(_ uint16, data []byte) { got = append(got, string(data)) })
	return c, &got
}

// TestStaticChannelReassembly joins chunks up to the length the first
// declares. A message that grows past it, or a chunk without a first
// chunk, is dropped, and no bytes stay reserved afterwards.
func TestStaticChannelReassembly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks [][]byte
		want   []string
	}{
		{"single", [][]byte{channelChunk(3, chunkFirst|chunkLast, "abc")}, []string{"abc"}},
		{"three chunks", [][]byte{
			channelChunk(6, chunkFirst, "ab"), channelChunk(6, 0, "cd"), channelChunk(6, chunkLast, "ef"),
		}, []string{"abcdef"}},
		{"exactly the declared length", [][]byte{
			channelChunk(4, chunkFirst, "ab"), channelChunk(4, chunkLast, "cd"),
		}, []string{"abcd"}},
		{"shorter than declared", [][]byte{
			channelChunk(9, chunkFirst, "ab"), channelChunk(9, chunkLast, "cd"),
		}, []string{"abcd"}},
		{"middle chunk past the declared length", [][]byte{
			channelChunk(4, chunkFirst, "ab"), channelChunk(4, 0, "cde"), channelChunk(4, chunkLast, "f"),
		}, nil},
		{"last chunk past the declared length", [][]byte{
			channelChunk(4, chunkFirst, "ab"), channelChunk(4, chunkLast, "cde"),
		}, nil},
		{"first chunk past the declared length", [][]byte{
			channelChunk(1, chunkFirst, "ab"), channelChunk(1, chunkLast, "c"),
		}, nil},
		{"without a first chunk", [][]byte{channelChunk(4, 0, "ab"), channelChunk(4, chunkLast, "cd")}, nil},
		{"restarted", [][]byte{
			channelChunk(9, chunkFirst, "ab"), channelChunk(4, chunkFirst, "xy"), channelChunk(4, chunkLast, "zw"),
		}, []string{"xyzw"}},
		{"single chunk ends a partial message", [][]byte{
			channelChunk(9, chunkFirst, "ab"), channelChunk(2, chunkFirst|chunkLast, "ok"), channelChunk(9, chunkLast, "cd"),
		}, []string{"ok"}},
		{"declared length over 64 MiB", [][]byte{
			channelChunk(64<<20+1, chunkFirst, "ab"), channelChunk(64<<20+1, chunkLast, "cd"),
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, got := channelClient()
			for _, chunk := range tc.chunks {
				c.handleVirtualChannelData(1004, chunk)
			}
			if !slices.Equal(*got, tc.want) || c.vcReassemblyTotal != 0 {
				t.Fatalf("delivered %q with %d bytes reserved, want %q", *got, c.vcReassemblyTotal, tc.want)
			}
		})
	}
	t.Run("short header", func(t *testing.T) {
		c, got := channelClient()
		short := channelChunk(2, chunkFirst|chunkLast, "ok")[:7]
		defer func() {
			if v := recover(); v != nil {
				t.Fatalf("reading a seven-byte header panicked: %v", v)
			}
		}()
		c.handleVirtualChannelData(1004, short)
		if len(*got) != 0 || c.vcReassemblyTotal != 0 {
			t.Fatalf("short header delivered %q with %d bytes reserved", *got, c.vcReassemblyTotal)
		}
	})
}

// TestStaticChannelMemoryLimit counts the length each unfinished message
// declares toward the 256 MiB limit across channels, so a fifth message
// of 64 MiB is refused until another finishes.
func TestStaticChannelMemoryLimit(t *testing.T) {
	c, got := channelClient()
	for id := uint16(1004); id < 1009; id++ {
		c.handleVirtualChannelData(id, channelChunk(64<<20, chunkFirst, "x"))
	}
	c.handleVirtualChannelData(1008, channelChunk(64<<20, chunkLast, "y"))
	c.handleVirtualChannelData(1004, channelChunk(64<<20, chunkLast, "y"))
	c.handleVirtualChannelData(1008, channelChunk(64<<20, chunkFirst, "x"))
	c.handleVirtualChannelData(1008, channelChunk(64<<20, chunkLast, "z"))
	if want := []string{"xy", "xz"}; !slices.Equal(*got, want) {
		t.Fatalf("delivered %q, want %q", *got, want)
	}
}

// TestSlowPathUnsupportedCompression drops a PDU compressed with RDP 6.0
// or 6.1 bulk compression, which the client cannot expand, or with MPPC
// data that does not decompress, instead of reading the compressed bytes
// as an update.
func TestSlowPathUnsupportedCompression(t *testing.T) {
	for _, compression := range []byte{0, mppc.FlagCompressed | mppc.TypeRDP6, mppc.FlagCompressed | mppc.TypeRDP61, mppc.FlagCompressed | mppc.TypeRDP5} {
		var updates int
		c := &Client{logPdu: discardLogger, logFp: discardLogger}
		c.OnBitmap(func(*BitmapUpdate) { updates++ })
		data := rdptest.SharePDU(pdu.PDUType2Update, compression, rdptest.BitmapPayload(0, 0, []byte{0xaa, 0xbb}))
		if err := c.handleSlowPathPDU(data); err != nil {
			t.Fatal(err)
		}
		want := 0
		if compression == 0 {
			want = 1
		}
		if updates != want {
			t.Fatalf("compression %#02x gave %d updates, want %d", compression, updates, want)
		}
	}
}

// TestCompressedShareLengths checks the bitmap itself and a later reference
// to its pixels on either side of the Font Map.
func TestCompressedShareLengths(t *testing.T) {
	first := rdptest.ShareData(pdu.PDUType2Update, 0, rdptest.BitmapPayload(0, 0, []byte{1, 2, 3, 4}))
	plain := rdptest.BitmapPayload(0, 0, []byte{7, 7, 7, 7})
	// One literal and a distance-one match supply the four pixel bytes.
	packet := rdptest.SharePDU(pdu.PDUType2Update, 0xe0, append(bytes.Clone(plain[:23]), 0xf0, 0x40))
	// At the front, match all four pixels from the previous bitmap.
	match := bulkBitmap(fastpath.FragSingle, 0x60, append(bytes.Clone(plain[:22]), 0xf0, 0x20))
	replay := append([]byte{0, byte(2 + len(match))}, match...)
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			original, n := drawDuringActivation(t, first, when)
			updated, m := drawDuringActivation(t, rdptest.ShareData(pdu.PDUType2Update, 0, plain), when)
			if n != 1 || m != 1 || bytes.Equal(original, updated) {
				t.Fatalf("control frames %x (%d calls) and %x (%d calls)", original, n, updated, m)
			}
			for _, tc := range []struct {
				name                        string
				total, expanded, compressed uint16
			}{
				{"complete", 43, 44, 43},
				{"short total", 1, 44, 43},
				{"short expanded", 43, 1, 43},
				{"short compressed", 43, 44, 1},
				{"long total", 44, 44, 43},
				{"long expanded", 43, 45, 43},
				{"long compressed", 43, 44, 44},
				{"truncated input", 44, 44, 44},
				{"trailing data", 42, 44, 42},
			} {
				data := bytes.Clone(packet)
				binary.LittleEndian.PutUint16(data, tc.total)
				binary.LittleEndian.PutUint16(data[12:], tc.expanded)
				binary.LittleEndian.PutUint16(data[16:], tc.compressed)
				want, count := original, 1
				if tc.name == "complete" {
					want, count = updated, 3
				}
				wire := slices.Concat(first, rdptest.SendData(1003, data), replay)
				got, calls := drawDuringActivation(t, wire, when)
				if calls != count || !bytes.Equal(got, want) {
					t.Errorf("%s: %d calls and pixels %x, want %d and %x", tc.name, calls, got, count, want)
				}
			}
		})
	}
}

// slowPathPointer builds a slow-path Server Pointer Update PDU with a
// message type and its pointer data.
func slowPathPointer(messageType uint16, data []byte) []byte {
	payload := binary.LittleEndian.AppendUint16(nil, messageType)
	payload = append(payload, 0, 0) // pad2Octets
	return rdptest.SharePDU(pdu.PDUType2Pointer, 0, append(payload, data...))
}

// pointerShape returns the fields of a 2×2 24-bit pointer of opaque
// black pixels that follow its color depth: cache index, hotspot, size,
// mask lengths, 32-bit for a large pointer, and masks.
func pointerShape(index, hotX, hotY uint16, large bool) []byte {
	b := binary.LittleEndian.AppendUint16(nil, index)
	for _, v := range []uint16{hotX, hotY, 2, 2} {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	if large {
		b = binary.LittleEndian.AppendUint32(b, 4)  // lengthAndMask
		b = binary.LittleEndian.AppendUint32(b, 12) // lengthXorMask
	} else {
		b = binary.LittleEndian.AppendUint16(b, 4)
		b = binary.LittleEndian.AppendUint16(b, 12)
	}
	// Two XOR rows of two black pixels, each padded to 6 bytes, then two
	// AND rows of 2 bytes, all clear: opaque.
	return append(b, make([]byte, 16)...)
}

// TestSlowPathPointerTypes sends a slow-path pointer update of each
// message type, numbered as MS-RDPBCGR 2.2.9.1.1.4 and FreeRDP number
// them, and checks what OnPointer reports: the shapes of new, color and
// large pointers, a cached shape, the system pointers, and nothing for a
// position, at (0, 0) or elsewhere.
func TestSlowPathPointerTypes(t *testing.T) {
	type seen struct {
		kind              byte
		index, hotX, hotY uint16
	}
	var got []seen
	c := &Client{logPdu: discardLogger, logPtr: discardLogger}
	c.OnPointer(func(u *PointerUpdate) { got = append(got, seen{u.Type, u.CacheIndex, u.HotSpotX, u.HotSpotY}) })
	depth := binary.LittleEndian.AppendUint16(nil, 24) // xorBpp
	for _, step := range []struct {
		messageType uint16
		data        []byte
	}{
		{0x0008, slices.Concat(depth, pointerShape(5, 1, 0, false))}, // new
		{0x0006, pointerShape(6, 0, 1, false)},                       // color
		{0x0009, slices.Concat(depth, pointerShape(7, 1, 1, true))},  // large
		{0x0007, binary.LittleEndian.AppendUint16(nil, 5)},           // cached
		// Read as system pointers, the positions would give the
		// default pointer and then none, the system pointers' reverse.
		{0x0001, binary.LittleEndian.AppendUint32(nil, 0)},      // system: SYSPTR_NULL
		{0x0003, []byte{100, 0, 50, 0}},                         // position (100, 50)
		{0x0001, binary.LittleEndian.AppendUint32(nil, 0x7F00)}, // system: SYSPTR_DEFAULT
		{0x0003, []byte{0, 0, 0, 0}},                            // position (0, 0)
	} {
		if err := c.handleSlowPathPDU(slowPathPointer(step.messageType, step.data)); err != nil {
			t.Fatal(err)
		}
	}
	want := []seen{
		{PointerShape, 5, 1, 0}, {PointerShape, 6, 0, 1}, {PointerShape, 7, 1, 1},
		{PointerShape, 5, 1, 0}, {kind: PointerNull}, {kind: PointerDefault},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("OnPointer saw %+v, want %+v", got, want)
	}
}

// TestPointerCacheBound sends new pointers under the last cache index the
// client advertises, the next one and the largest, then a cached update
// of the first two: only the first shape is reported and cached, and the
// cached update past the cache is reported as a miss.
func TestPointerCacheBound(t *testing.T) {
	const last = uint16(caps.PointerCacheSize - 1)
	type seen struct {
		kind  byte
		index uint16
	}
	var got []seen
	c := &Client{logPdu: discardLogger, logPtr: discardLogger}
	c.OnPointer(func(u *PointerUpdate) { got = append(got, seen{u.Type, u.CacheIndex}) })
	depth := binary.LittleEndian.AppendUint16(nil, 24) // xorBpp
	for _, step := range []struct {
		messageType uint16
		data        []byte
	}{
		{0x0008, slices.Concat(depth, pointerShape(last, 0, 0, false))},   // new
		{0x0008, slices.Concat(depth, pointerShape(last+1, 0, 0, false))}, // new
		{0x0008, slices.Concat(depth, pointerShape(0xFFFF, 0, 0, false))}, // new
		{0x0007, binary.LittleEndian.AppendUint16(nil, last)},             // cached
		{0x0007, binary.LittleEndian.AppendUint16(nil, last+1)},           // cached
	} {
		if err := c.handleSlowPathPDU(slowPathPointer(step.messageType, step.data)); err != nil {
			t.Fatal(err)
		}
	}
	want := []seen{{PointerShape, last}, {PointerShape, last}, {PointerCached, last + 1}}
	if !slices.Equal(got, want) {
		t.Fatalf("OnPointer saw %+v, want %+v", got, want)
	}
	if c.pointerCache[last] == nil {
		t.Fatalf("the client's cache has no pointer at index %d", last)
	}
}

// pointerFragment builds a fast-path pointer-null update fragment, which
// the client reports whatever data it carries.
func pointerFragment(frag byte, data []byte) []byte {
	b := []byte{fastpath.UpdatePtrNull | frag<<4}
	b = binary.LittleEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...)
}

// TestFastPathFragmentsAfterDispatch discards a last fragment that
// follows a completed reassembly instead of sending it again.
func TestFastPathFragmentsAfterDispatch(t *testing.T) {
	var pointers int
	c := &Client{logFp: discardLogger}
	c.OnPointer(func(*PointerUpdate) { pointers++ })
	c.handleFastPathPDU(0, slices.Concat(pointerFragment(fastpath.FragFirst, []byte{1}),
		pointerFragment(fastpath.FragLast, []byte{2}), pointerFragment(fastpath.FragLast, []byte{3})))
	if pointers != 1 {
		t.Fatalf("%d pointer updates, want 1", pointers)
	}
}

// TestFastPathReassemblyLimit dispatches a fragmented update of exactly
// 64 MiB and drops one whose last fragment goes past it.
func TestFastPathReassemblyLimit(t *testing.T) {
	// Send one fragment per packet. Reuse the same input and preallocate
	// the output so the test never builds a second 64 MiB message.
	full := make([]byte, 16<<10-1)
	next := pointerFragment(fastpath.FragNext, full)
	buf := make([]byte, 0, maxFragReassembly+1)
	n := maxFragReassembly / len(full)
	for _, lastLen := range []int{maxFragReassembly - n*len(full), maxFragReassembly - n*len(full) + 1} {
		t.Run(fmt.Sprint(lastLen), func(t *testing.T) {
			var pointers int
			c := &Client{logFp: discardLogger, fragBuf: buf}
			c.OnPointer(func(*PointerUpdate) { pointers++ })
			c.handleFastPathPDU(0, pointerFragment(fastpath.FragFirst, full))
			for range n - 1 {
				c.handleFastPathPDU(0, next)
			}
			if len(c.fragBuf) != n*len(full) || pointers != 0 {
				t.Fatalf("before final fragment: buffered %d bytes, %d updates", len(c.fragBuf), pointers)
			}
			c.handleFastPathPDU(0, pointerFragment(fastpath.FragLast, full[:lastLen]))
			// A last fragment without a first one, here after the
			// reassembly was dropped or completed, is discarded.
			c.handleFastPathPDU(0, pointerFragment(fastpath.FragLast, full[:1]))
			want := 1
			if n*len(full)+lastLen > maxFragReassembly {
				want = 0
			}
			if pointers != want {
				t.Fatalf("%d pointer updates for a last fragment of %d bytes, want %d", pointers, lastLen, want)
			}
		})
	}
}

// TestReceiveLoopDispatch delivers a static channel message from a Send
// Data Indication, then ends the session on a Disconnect Provider
// Ultimatum before reading on.
func TestReceiveLoopDispatch(t *testing.T) {
	c, err := NewClient(&Options{Host: "example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	conn := &packetCapture{}
	c.tpktConn = tpkt.NewConn(conn, discardLogger)
	c.ioChannelID = 1003
	c.channelMap = map[uint16]string{1004: "test"}
	var got []string
	c.registerChannelHandler("test", func(_ uint16, data []byte) { got = append(got, string(data)) })
	var disconnect error
	c.OnDisconnect(func(err error) { disconnect = err })

	indication := mcs.EncodeSendDataRequest(1007, 1004, channelChunk(2, chunkFirst|chunkLast, "hi"))
	indication[0] = mcs.DomainMCSPDUSendDataIndication
	ultimatum := []byte{mcs.DomainMCSPDUDisconnectProviderUltimatum | 1, 0x80}
	conn.input.Reset(slices.Concat(rdptest.DataTPDU(indication), rdptest.DataTPDU(ultimatum), rdptest.DataTPDU(indication)))
	c.receiveLoop()
	if !slices.Equal(got, []string{"hi"}) || !errors.Is(disconnect, ErrDisconnected) {
		t.Fatalf("delivered %q, disconnect %v", got, disconnect)
	}
}
