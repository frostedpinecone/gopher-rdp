package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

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
		{"short header", [][]byte{channelChunk(2, chunkFirst|chunkLast, "ok")[:7]}, nil},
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

// sharePDU wraps a payload of the given type in Share Control and
// Share Data headers with the given compression flags.
func sharePDU(pduType2, compression byte, payload []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, uint16(18+len(payload)))
	b = binary.LittleEndian.AppendUint16(b, pdu.TypeData)
	b = binary.LittleEndian.AppendUint16(b, 1002)
	b = binary.LittleEndian.AppendUint32(b, 0x10000)
	b = append(b, 0, 1)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(payload)))
	b = append(b, pduType2, compression)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(payload)))
	return append(b, payload...)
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
		data := sharePDU(pdu.PDUType2Update, compression, buildBitmapPayload([]byte{0xaa, 0xbb}))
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
	full := bytes.Repeat([]byte{0}, 0xffff)
	n := maxFragReassembly / len(full)
	for _, lastLen := range []int{maxFragReassembly - n*len(full), maxFragReassembly - n*len(full) + 1} {
		t.Run(fmt.Sprint(lastLen), func(t *testing.T) {
			var pointers int
			c := &Client{logFp: discardLogger}
			c.OnPointer(func(*PointerUpdate) { pointers++ })
			data := pointerFragment(fastpath.FragFirst, full)
			for range n - 1 {
				data = append(data, pointerFragment(fastpath.FragNext, full)...)
			}
			data = append(data, pointerFragment(fastpath.FragLast, full[:lastLen])...)
			c.handleFastPathPDU(0, data)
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

// dataTPDU wraps an MCS PDU in TPKT and X.224 Data headers.
func dataTPDU(mcsPDU []byte) []byte {
	b := binary.BigEndian.AppendUint16([]byte{3, 0}, uint16(7+len(mcsPDU)))
	return slices.Concat(b, []byte{2, 0xf0, 0x80}, mcsPDU)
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
	conn.input.Reset(slices.Concat(dataTPDU(indication), dataTPDU(ultimatum), dataTPDU(indication)))
	c.receiveLoop()
	if !slices.Equal(got, []string{"hi"}) || !errors.Is(disconnect, ErrDisconnected) {
		t.Fatalf("delivered %q, disconnect %v", got, disconnect)
	}
}
