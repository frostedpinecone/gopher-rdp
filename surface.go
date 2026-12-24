package rdp

import (
	"context"
	"encoding/binary"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/nscodec"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// handleSurfaceCommands parses surface command PDUs (frame markers) and
// sends frame acknowledge responses. The server uses frame markers to track
// rendering progress; the client must acknowledge them when advertising
// CAPSTYPE_FRAME_ACKNOWLEDGE.
//
// Surface command format: cmdType(2 LE) + cmdData...
// Frame marker:  cmdType=0x0004, frameAction(2 LE) + frameId(4 LE)
// frameAction: 0x0000=BEGIN, 0x0001=END
func (c *Client) handleSurfaceCommands(data []byte) {
	off := 0
	for off+2 <= len(data) {
		cmdType := binary.LittleEndian.Uint16(data[off : off+2])
		off += 2
		c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface cmd", util.Hex4("type", cmdType))
		switch cmdType {
		case 0x0004: // CMDTYPE_FRAME_MARKER
			if off+6 > len(data) {
				return
			}
			frameAction := binary.LittleEndian.Uint16(data[off : off+2])
			frameID := binary.LittleEndian.Uint32(data[off+2 : off+6])
			off += 6
			if frameAction == 0x0001 { // FRAME_END
				c.sendFrameAcknowledge(frameID)
			}
		case 0x0001, 0x0006: // CMDTYPE_SET_SURFACE_BITS, CMDTYPE_STREAM_SURFACE_BITS
			// TS_SURFCMD_SET_SURF_BITS / TS_SURFCMD_STREAM_SURF_BITS (MS-RDPBCGR 2.2.9.2.1):
			//   destLeft(2) + destTop(2) + destRight(2) + destBottom(2)
			// followed immediately by TS_BITMAP_DATA_EX (MS-RDPBCGR 2.2.9.2.3):
			//   bpp(1) + flags(1) + reserved(1) + codecID(1) + width(2) + height(2) + bitmapDataLength(4)
			// Total header: 8 + 12 = 20 bytes minimum
			if off+20 > len(data) {
				c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: header truncated", slog.Int("off", off), slog.Int("need", off+20), slog.Int("have", len(data)))
				return
			}
			destLeft := int(binary.LittleEndian.Uint16(data[off : off+2]))
			destTop := int(binary.LittleEndian.Uint16(data[off+2 : off+4]))
			// off+4: destRight(2), off+6: destBottom(2) — not needed, dimensions from TS_BITMAP_DATA_EX

			// TS_BITMAP_DATA_EX starts at off+8
			// bpp := data[off+8]
			// flags := data[off+9]
			// reserved := data[off+10]
			codecID := data[off+11]
			width := int(binary.LittleEndian.Uint16(data[off+12 : off+14]))
			height := int(binary.LittleEndian.Uint16(data[off+14 : off+16]))
			bitmapDataLength := int(binary.LittleEndian.Uint32(data[off+16 : off+20]))
			payloadStart := off + 20
			if payloadStart+bitmapDataLength > len(data) {
				c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "surface bits: payload truncated", slog.Int("off", off), slog.Int("bitmapDataLen", bitmapDataLength), slog.Int("totalLen", len(data)))
				return
			}
			payload := data[payloadStart : payloadStart+bitmapDataLength]

			c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface bits", util.Hex2("codecID", codecID), slog.Int("width", width), slog.Int("height", height), slog.Int("x", destLeft), slog.Int("y", destTop), slog.Int("bytes", bitmapDataLength))
			c.handleSurfaceBits(destLeft, destTop, codecID, width, height, payload)

			// Advance past the entire command: dest rect(8) + TS_BITMAP_DATA_EX header(12) + bitmapData
			off = payloadStart + bitmapDataLength
		default:
			// Unknown surface command — can't determine length, stop parsing.
			return
		}
	}
}

// handleSurfaceBits decodes a codec-compressed bitmap and writes it to
// the framebuffer. It sends the decoded buffer to the display directly,
// avoiding the second copy that emitDirtyRect makes.
func (c *Client) handleSurfaceBits(destLeft, destTop int, codecID byte, width, height int, payload []byte) {
	c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "surface bits", util.Hex2("codecID", codecID), slog.Int("width", width), slog.Int("height", height), slog.Int("x", destLeft), slog.Int("y", destTop), slog.Int("bytes", len(payload)))
	var data []byte
	switch codecID {
	case 0x01: // NSCodec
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
	case 0x00: // Uncompressed
		data = payload
	default:
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "unsupported surface codec", util.Hex2("codecID", codecID))
		return
	}

	c.stats.drew = true
	if c.framebuf != nil {
		c.framebuf.WriteRect(destLeft, destTop, width, height, data)
	}
	if fn := loadCallback(c, &c.onBitmap); fn != nil {
		fn(&BitmapUpdate{
			X: destLeft, Y: destTop, Width: width, Height: height,
			BitsPerPixel: 32,
			Data:         data,
		})
	}
}

// sendFrameAcknowledge sends a TS_FRAME_ACKNOWLEDGE_PDU for a completed frame.
func (c *Client) sendFrameAcknowledge(frameID uint32) {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], frameID)
	_ = c.sendDataPDU(pdu.PDUType2FrameAcknowledge, buf[:])
}
