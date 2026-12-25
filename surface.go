package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/nscodec"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// Surface command types (MS-RDPBCGR 2.2.9.1.2.1.10.1).
const (
	// surfCmdSetBits draws a bitmap rectangle onto the desktop surface.
	surfCmdSetBits uint16 = 0x0001
	// surfCmdFrameMark marks the start or end of a server frame.
	surfCmdFrameMark uint16 = 0x0004
	// surfCmdStreamBits streams bitmap rectangles onto the desktop surface.
	surfCmdStreamBits uint16 = 0x0006
)

// TS_BITMAP_DATA_EX header sizes, flags and codec IDs (MS-RDPBCGR 2.2.9.2.1.1).
const (
	// surfBitsFixedSize is destRect (8) plus fixed TS_BITMAP_DATA_EX (12).
	surfBitsFixedSize = 20
	// surfExHeaderSize is the optional TS_COMPRESSED_BITMAP_HEADER_EX size.
	surfExHeaderSize = 24
	// surfFlagExHeader marks that TS_COMPRESSED_BITMAP_HEADER_EX is present.
	surfFlagExHeader byte = 0x01
	// surfFrameEnd marks the end of a surface frame (MS-RDPBCGR 2.2.9.2.3).
	surfFrameEnd uint16 = 0x0001
	// surfCodecNone identifies uncompressed pixel data in wire format.
	surfCodecNone byte = 0x00
	// surfCodecNSCodec identifies NSCodec-compressed pixel data.
	surfCodecNSCodec byte = 0x01
)

// handleSurfaceCommands parses surface command PDUs (frame markers and
// surface bits) and sends frame acknowledge responses. The server uses
// frame markers to track rendering progress; the client must acknowledge
// them when advertising CAPSTYPE_FRAME_ACKNOWLEDGE.
func (c *Client) handleSurfaceCommands(data []byte) error {
	off := 0
	for off+2 <= len(data) {
		cmdType := binary.LittleEndian.Uint16(data[off : off+2])
		off += 2
		c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface cmd", util.Hex4("type", cmdType))
		switch cmdType {
		case surfCmdFrameMark:
			if off+6 > len(data) {
				return nil
			}
			frameAction := binary.LittleEndian.Uint16(data[off : off+2])
			frameID := binary.LittleEndian.Uint32(data[off+2 : off+6])
			off += 6
			if frameAction != surfFrameEnd {
				continue
			}
			if err := c.sendFrameAcknowledge(frameID); err != nil {
				return fmt.Errorf("acknowledging surface frame %d: %w", frameID, err)
			}
		case surfCmdSetBits, surfCmdStreamBits:
			nextOff, ok := c.dispatchSurfaceBits(data, off)
			if !ok {
				return nil
			}
			off = nextOff
		default:
			// Unknown surface command — can't determine length, stop parsing.
			return nil
		}
	}
	return nil
}

// dispatchSurfaceBits parses one Set Surface Bits or Stream Surface Bits
// command starting at off, dispatches its bitmap, and returns the offset
// of the next command.
func (c *Client) dispatchSurfaceBits(data []byte, off int) (int, bool) {
	// TS_SURFCMD_SET_SURF_BITS / TS_SURFCMD_STREAM_SURF_BITS (MS-RDPBCGR 2.2.9.2.1):
	//   destLeft(2) + destTop(2) + destRight(2) + destBottom(2)
	// followed immediately by TS_BITMAP_DATA_EX (MS-RDPBCGR 2.2.9.2.1.1):
	//   bpp(1) + flags(1) + reserved(1) + codecID(1) + width(2) + height(2) +
	//   bitmapDataLength(4) + [exBitmapDataHeader(24)] + bitmapData
	if off+surfBitsFixedSize > len(data) {
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: header truncated",
			slog.Int("off", off), slog.Int("need", off+surfBitsFixedSize), slog.Int("have", len(data)))
		return 0, false
	}
	destLeft := int(binary.LittleEndian.Uint16(data[off : off+2]))
	destTop := int(binary.LittleEndian.Uint16(data[off+2 : off+4]))
	bpp := int(data[off+8])
	flags := data[off+9]
	codecID := data[off+11]
	width := int(binary.LittleEndian.Uint16(data[off+12 : off+14]))
	height := int(binary.LittleEndian.Uint16(data[off+14 : off+16]))
	bitmapDataLen := binary.LittleEndian.Uint32(data[off+16 : off+20])

	payloadStart := off + surfBitsFixedSize
	if flags&surfFlagExHeader != 0 {
		payloadStart += surfExHeaderSize
	}
	if payloadStart > len(data) || int64(bitmapDataLen) > int64(len(data)-payloadStart) {
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: payload truncated",
			slog.Int("off", off), slog.Uint64("bitmapDataLen", uint64(bitmapDataLen)), slog.Int("totalLen", len(data)))
		return 0, false
	}
	payloadEnd := payloadStart + int(bitmapDataLen)
	payload := data[payloadStart:payloadEnd]

	c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface bits",
		util.Hex2("codecID", codecID), slog.Int("bpp", bpp),
		slog.Int("width", width), slog.Int("height", height),
		slog.Int("x", destLeft), slog.Int("y", destTop), slog.Int("bytes", len(payload)))
	c.handleSurfaceBits(destLeft, destTop, bpp, codecID, width, height, payload)
	return payloadEnd, true
}

// handleSurfaceBits decodes a surface bitmap, writes it to the
// framebuffer, and delivers it to the bitmap callback. Uncompressed 32 bpp
// wire pixels (BGRX) are converted to opaque RGBA; other depths follow
// [Client.drawBitmap].
func (c *Client) handleSurfaceBits(destLeft, destTop, bpp int, codecID byte, width, height int, payload []byte) {
	var data []byte
	outBpp := 32
	switch codecID {
	case surfCodecNSCodec:
		var err error
		c.decompBuf, c.nscodecBuf, err = nscodec.Decompress(c.decompBuf, c.nscodecBuf, width, height, payload, c.logFp)
		if err != nil {
			c.logFp.LogAttrs(context.Background(), slog.LevelError, "nscodec decompression failed", slog.Any("err", err))
			return
		}
		// Force alpha=0xFF — RDP desktops are always fully opaque.
		// Servers often send alpha=0 which causes transparency artifacts.
		for i := 3; i < len(c.decompBuf); i += 4 {
			c.decompBuf[i] = 0xFF
		}
		data = c.decompBuf
	case surfCodecNone:
		pixels, err := uncompressedRows(c.decompBuf, width, height, bpp, payload)
		if err != nil {
			c.logFp.LogAttrs(context.Background(), slog.LevelError, "uncompressed surface bits invalid", slog.Any("err", err))
			return
		}
		c.decompBuf = pixels
		data = pixels
		outBpp = bpp
	default:
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "unsupported surface codec", util.Hex2("codecID", codecID))
		return
	}

	c.stats.drew = true
	if c.framebuf != nil {
		c.framebufMu.Lock()
		c.framebuf.WriteRectBpp(destLeft, destTop, width, height, outBpp, width, data)
		c.framebufMu.Unlock()
	}
	if outBpp == 8 && c.framebuf != nil {
		c.emitDirtyRect(destLeft, destTop, width, height)
	} else if fn := loadCallback(c, &c.onBitmap); fn != nil {
		fn(&BitmapUpdate{
			X: destLeft, Y: destTop, Width: width, Height: height,
			BitsPerPixel: outBpp,
			Data:         data,
		})
	}
}

// sendFrameAcknowledge replies only when this activation negotiated
// both surface commands and frame acknowledgements in Confirm Active.
func (c *Client) sendFrameAcknowledge(frameID uint32) error {
	const required = 1<<caps.TypeSurfaceCommands | 1<<caps.TypeFrameAcknowledge
	if c.serverCaps&required != required || !c.opts.GFX {
		return nil
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], frameID)
	return c.sendDataPDU(pdu.PDUType2FrameAcknowledge, buf[:])
}
