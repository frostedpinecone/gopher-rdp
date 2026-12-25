package rdp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
)

// buildSurfacePixel encodes one 1×1 Set Surface Bits or Stream Surface
// Bits command at (x, 0) with an optional 24-byte extended header.
func buildSurfacePixel(cmd, x uint16, bpp, codec byte, extra, payload []byte) []byte {
	hdr := make([]byte, 0, 2+surfBitsFixedSize+len(extra)+len(payload))
	hdr = binary.LittleEndian.AppendUint16(hdr, cmd)
	hdr = binary.LittleEndian.AppendUint16(hdr, x)
	hdr = binary.LittleEndian.AppendUint16(hdr, 0)
	hdr = binary.LittleEndian.AppendUint16(hdr, x+1)
	hdr = binary.LittleEndian.AppendUint16(hdr, 1)
	flags := byte(0)
	if len(extra) != 0 {
		flags = surfFlagExHeader
	}
	hdr = append(hdr, bpp, flags, 0, codec)
	hdr = binary.LittleEndian.AppendUint16(hdr, 1)
	hdr = binary.LittleEndian.AppendUint16(hdr, 1)
	hdr = binary.LittleEndian.AppendUint32(hdr, uint32(len(payload)))
	hdr = append(hdr, extra...)
	return append(hdr, payload...)
}

// buildFrameMarker encodes a CMDTYPE_FRAME_MARKER command.
func buildFrameMarker(action uint16, frameID uint32) []byte {
	buf := make([]byte, 0, 8)
	buf = binary.LittleEndian.AppendUint16(buf, surfCmdFrameMark)
	buf = binary.LittleEndian.AppendUint16(buf, action)
	return binary.LittleEndian.AppendUint32(buf, frameID)
}

// TestSurfaceAckNegotiation changes the server's offer on each activation.
// Each frame reply must match the client's current Confirm Active.
func TestSurfaceAckNegotiation(t *testing.T) {
	c, conn := connectedClient(t)
	c.logFp, c.logX224 = discardLogger, discardLogger
	for i, offer := range []bool{true, false, true, true} {
		c.opts.GFX = i != 3
		sets := []byte{28, 0, 12, 0, 0x52, 0, 0, 0, 0, 0, 0, 0}
		count := byte(1)
		if offer {
			sets = append(sets, 30, 0, 8, 0, 32, 0, 0, 0)
			count++
		}
		hdr := []byte{byte(22 + len(sets)), 0, 0x11, 0, 0xea, 3, 1, 2, 3, 4, 0, 0, byte(4 + len(sets)), 0, count, 0, 0, 0}
		demand := rdptest.SendData(1003, slices.Concat(hdr, sets, []byte{5, 6, 7, 8}))
		conn.input.Reset(slices.Concat(demand, rdptest.Synchronize(), rdptest.Cooperate(), rdptest.FontMap()))
		conn.packets = nil
		if err := c.handleReactivation(); err != nil {
			t.Fatal(err)
		}
		confirm := conn.packets[0][15:]
		reply, err := caps.DecodeCapabilitySets(discardLogger, confirm[26:], binary.LittleEndian.Uint16(confirm[22:]))
		if err != nil {
			t.Fatal(err)
		}
		negotiated := slices.ContainsFunc(reply, func(set caps.CapabilitySet) bool { return set.Type == 30 })
		if negotiated != (offer && c.opts.GFX) {
			t.Fatalf("exchange %d: unexpected capability %t", i, negotiated)
		}
		conn.packets = nil
		id := byte(42 + i)
		c.handleSurfaceCommands([]byte{4, 0, 0, 0, id, 0, 0, 0, 4, 0, 1, 0, id, 0, 0, 0})
		if negotiated {
			if len(conn.packets) != 1 || clientPDUName(conn.packets[0]) != "type 56" ||
				!bytes.HasSuffix(conn.packets[0], []byte{id, 0, 0, 0}) {
				t.Errorf("frame %d: replies %x", id, conn.packets)
			}
		} else if len(conn.packets) != 0 {
			t.Errorf("frame %d: unnegotiated acknowledgement %x", id, conn.packets)
		}
	}
}

// TestSurfaceAckFailure fails a frame reply both while activating and
// on an active connection. The next packet must remain unread.
func TestSurfaceAckFailure(t *testing.T) {
	for _, name := range []string{"active", "finalization"} {
		t.Run(name, func(t *testing.T) {
			c, err := NewClient(&Options{Host: "example.invalid", GFX: true, Logger: discardLogger})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.userChannelID, c.ioChannelID = 1006, 1003
			c.serverCaps = 1<<caps.TypeSurfaceCommands | 1<<caps.TypeFrameAcknowledge
			packet := []byte{0, 13, 4, 8, 0, 4, 0, 1, 0, 42, 0, 0, 0}
			if name == "finalization" {
				// Split the command across two fast-path fragments.
				packet = []byte{0, 16, 0x24, 4, 0, 4, 0, 1, 0, 0x14, 4, 0, 42, 0, 0, 0}
			}
			conn := &finalizationConn{failWrite: "> type 56", packets: []serverPacket{{"frame", packet}, syncPDU}}
			c.tpktConn = tpkt.NewConn(conn, discardLogger)
			if name == "active" {
				c.setState(StateConnected)
				var causes []error
				c.OnDisconnect(func(err error) { causes = append(causes, err) })
				c.receiveLoop()
				if len(causes) != 1 || !errors.Is(causes[0], io.ErrShortWrite) || !errors.Is(c.DisconnectCause(), io.ErrShortWrite) {
					t.Errorf("disconnects %v, cause %v, want the short write", causes, c.DisconnectCause())
				}
			} else if err := c.handleFinalization(); !errors.Is(err, io.ErrShortWrite) || !errors.Is(err, ErrFinalizationFailed) {
				t.Errorf("finalization returned %v, want the short write", err)
			}
			if i := slices.Index(conn.events, "< frame"); i < 0 || !slices.Equal(conn.events[i:], []string{"< frame", "> type 56"}) {
				t.Errorf("expected exactly one acknowledgement and no further reads, got %v", conn.events)
			}
		})
	}
}

// TestSurfaceBitsExtendedHeader verifies that Set and Stream Surface Bits
// skip the optional 24-byte extended bitmap header, decode the pixels
// identically to the plain form, and continue to a following surface
// command and frame marker acknowledgment.
func TestSurfaceBitsExtendedHeader(t *testing.T) {
	firstWire := []byte{0x11, 0x22, 0x33, 0x00}
	firstWant := []byte{0x33, 0x22, 0x11, 0xFF}
	secondWire := []byte{0x44, 0x55, 0x66, 0x4D}
	secondWant := []byte{0x66, 0x55, 0x44, 0xFF}
	extra := make([]byte, surfExHeaderSize)
	extra[4] = 7 // lowUniqueId

	nextCmd := buildSurfacePixel(surfCmdSetBits, 1, 32, surfCodecNone, nil, secondWire)
	marker := buildFrameMarker(surfFrameEnd, 42)

	for _, cmd := range []uint16{surfCmdSetBits, surfCmdStreamBits} {
		for _, ext := range [][]byte{nil, extra} {
			f := newBitmapFixture(t)
			capConn := &packetCapture{}
			f.c.tpktConn = tpkt.NewConn(capConn, discardLogger)
			f.c.opts = &Options{GFX: true}
			f.c.serverCaps = 1<<caps.TypeSurfaceCommands | 1<<caps.TypeFrameAcknowledge
			f.c.userChannelID = 1006
			f.c.ioChannelID = 1003
			f.c.shareID.Store(0x12345678)

			stream := slices.Concat(
				buildSurfacePixel(cmd, 0, 32, surfCodecNone, ext, firstWire),
				nextCmd,
				marker,
			)
			f.c.handleSurfaceCommands(stream)

			if len(f.updates) != 2 {
				t.Fatalf("cmd=%#x ext=%t: got %d updates, want 2", cmd, ext != nil, len(f.updates))
			}
			if got := f.pixel(0, 0); got != [4]byte(firstWant) {
				t.Errorf("cmd=%#x ext=%t: pixel(0,0) = %x, want %x", cmd, ext != nil, got, firstWant)
			}
			if got := f.pixel(1, 0); got != [4]byte(secondWant) {
				t.Errorf("cmd=%#x ext=%t: pixel(1,0) = %x, want %x", cmd, ext != nil, got, secondWant)
			}
			if !bytes.Equal(f.updates[0].Data, firstWant) || !bytes.Equal(f.updates[1].Data, secondWant) {
				t.Errorf("cmd=%#x ext=%t: callbacks %x and %x, want %x and %x",
					cmd, ext != nil, f.updates[0].Data, f.updates[1].Data, firstWant, secondWant)
			}
			if len(capConn.packets) != 1 {
				t.Fatalf("cmd=%#x ext=%t: got %d frame acks, want 1", cmd, ext != nil, len(capConn.packets))
			}
			ackPkt := capConn.packets[0]
			if len(ackPkt) < 4 || binary.LittleEndian.Uint32(ackPkt[len(ackPkt)-4:]) != 42 {
				t.Errorf("cmd=%#x ext=%t: frame ack payload %x does not end with frameID 42", cmd, ext != nil, ackPkt)
			}
		}
	}
}

// TestSurfaceBitsUncompressedFormats checks BGRX-to-opaque-RGBA conversion
// at 32 bpp (including alpha 0, 77 and 255), lower color depths (24, 16,
// 15 and 8 bpp), NSCodec opacity control, and rejection of truncated or
// unsupported payloads.
func TestSurfaceBitsUncompressedFormats(t *testing.T) {
	t.Run("32bpp BGRX and opacity", func(t *testing.T) {
		want := [4]byte{0xC8, 0x64, 0x1E, 0xFF}
		for _, cmd := range []uint16{surfCmdSetBits, surfCmdStreamBits} {
			for _, alpha := range []byte{0, 77, 255} {
				f := newBitmapFixture(t)
				// Wire BGRX: B=0x1E, G=0x64, R=0xC8, A=alpha.
				wire := []byte{0x1E, 0x64, 0xC8, alpha}
				f.c.handleSurfaceCommands(buildSurfacePixel(cmd, 0, 32, surfCodecNone, nil, wire))
				f.expectUpdate([4]int{0, 0, 1, 1})
				if got := f.pixel(0, 0); got != want {
					t.Errorf("cmd=%#x alpha=%d: framebuf = %x, want %x", cmd, alpha, got, want)
				}
				if u := f.updates[0]; u.BitsPerPixel != 32 || !bytes.Equal(u.Data, want[:]) {
					t.Errorf("cmd=%#x alpha=%d: callback bpp=%d data=%x, want 32 %x", cmd, alpha, u.BitsPerPixel, u.Data, want)
				}
			}
		}
	})

	t.Run("24, 16, 15 and 8 bpp", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			bpp     byte
			wire    []byte
			wantFB  [4]byte
			wantBpp int
			wantCB  []byte
		}{
			{"24bpp BGR", 24, []byte{0x11, 0x22, 0x33}, [4]byte{0x33, 0x22, 0x11, 0xFF}, 24, []byte{0x11, 0x22, 0x33}},
			{"16bpp RGB565 red", 16, []byte{0x00, 0xF8}, [4]byte{0xFF, 0x00, 0x00, 0xFF}, 16, []byte{0x00, 0xF8}},
			{"15bpp RGB555 green", 15, []byte{0xE0, 0x03}, [4]byte{0x00, 0xFF, 0x00, 0xFF}, 15, []byte{0xE0, 0x03}},
			{"8bpp paletted", 8, []byte{5}, [4]byte{12, 34, 56, 255}, 32, []byte{12, 34, 56, 255}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newBitmapFixture(t)
				f.c.framebuf.Palette[5] = [3]byte{12, 34, 56}
				f.c.handleSurfaceCommands(buildSurfacePixel(surfCmdSetBits, 0, tc.bpp, surfCodecNone, nil, tc.wire))
				if len(f.updates) != 1 {
					t.Fatalf("got %d callbacks, want 1", len(f.updates))
				}
				if got := f.pixel(0, 0); got != tc.wantFB {
					t.Errorf("framebuf = %x, want %x", got, tc.wantFB)
				}
				if u := f.updates[0]; u.X != 0 || u.Y != 0 || u.Width != 1 || u.Height != 1 || u.BitsPerPixel != tc.wantBpp || !bytes.Equal(u.Data, tc.wantCB) {
					t.Errorf("callback %+v, want 0,0 1x1 bpp=%d data=%x", u, tc.wantBpp, tc.wantCB)
				}
			})
		}
	})

	t.Run("truncated and invalid payloads rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"short uncompressed 32bpp", buildSurfacePixel(surfCmdSetBits, 0, 32, surfCodecNone, nil, []byte{1, 2, 3})},
			{"unsupported bpp", buildSurfacePixel(surfCmdSetBits, 0, 4, surfCodecNone, nil, []byte{1})},
			{"truncated extended header", func() []byte {
				b := buildSurfacePixel(surfCmdSetBits, 0, 32, surfCodecNone, nil, []byte{1, 2, 3, 4})
				b[11] = surfFlagExHeader // declare 24-byte header that is absent
				return b
			}()},
			{"huge bitmapDataLength", func() []byte {
				b := buildSurfacePixel(surfCmdSetBits, 0, 32, surfCodecNone, nil, []byte{1, 2, 3, 4})
				binary.LittleEndian.PutUint32(b[18:22], 0xFFFFFFFF)
				return b
			}()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newBitmapFixture(t)
				before := f.pixel(0, 0)
				f.c.handleSurfaceCommands(tc.data)
				if len(f.updates) != 0 {
					t.Errorf("got %d callbacks for %s, want 0", len(f.updates), tc.name)
				}
				if got := f.pixel(0, 0); got != before {
					t.Errorf("framebuffer modified from %x to %x for %s", before, got, tc.name)
				}
			})
		}
	})

	t.Run("NSCodec opacity control", func(t *testing.T) {
		f := newBitmapFixture(t)
		ns := []byte{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 45, 0, 0, 0}
		f.c.handleSurfaceCommands(buildSurfacePixel(surfCmdStreamBits, 0, 32, surfCodecNSCodec, nil, ns))
		f.expectUpdate([4]int{0, 0, 1, 1})
		if got := f.pixel(0, 0); got != [4]byte{45, 45, 45, 255} {
			t.Errorf("NSCodec framebuf = %x, want opaque grey", got)
		}
	})
}
