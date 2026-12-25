package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// sendDataPDU assembles a Share Data PDU in the reusable send buffer.
// Standard RDP Security adds a header and MAC before the encrypted data.
func (c *Client) sendDataPDU(pduType2 uint8, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeDataLocked(pduType2, payload)
}

// writeDataLocked writes a Share Data PDU while the caller owns writeMu.
func (c *Client) writeDataLocked(pduType2 uint8, payload []byte) error {
	securitySize := 0
	if c.crypto != nil {
		securitySize = 12
	}
	size := securitySize + pdu.ShareDataOverhead + len(payload)
	// Reserve TPKT and X.224, then validate the MCS length before growing
	// the buffer or advancing the encryption state.
	header := [15]byte{tpkt.Version, 0, 0, 0, 2, x224.TypeData, 0x80}
	prefix := mcs.AppendSendDataHeader(header[:7], c.userChannelID, c.ioChannelID, size)
	if prefix == nil {
		return fmt.Errorf("cannot encode MCS header for user %d with %d bytes", c.userChannelID, size)
	}
	c.sendBuf = slices.Grow(c.sendBuf[:0], len(prefix)+size)
	buf := c.sendBuf[:len(prefix)+securitySize]
	copy(buf, prefix)
	buf = pdu.AppendShareDataPDU(buf, c.shareID.Load(), pduType2, c.userChannelID, payload)
	total := len(buf)
	if total == 0 || total > tpkt.MaxPacketSize {
		return fmt.Errorf("invalid share packet size %d", total)
	}
	binary.BigEndian.PutUint16(buf[2:4], uint16(total))
	if c.crypto != nil {
		c.crypto.EncryptInPlace(buf[len(prefix):], sec.Encrypt)
	}
	return c.tpktConn.WriteDirect(buf)
}

// decodeSharePDU recognizes redirects and server disconnects both during
// activation and on an active desktop. A Share Data PDU retains its type
// even if the compressed payload cannot be expanded.
func (c *Client) decodeSharePDU(data []byte) (control uint16, kind uint8, payload []byte, err error) {
	sc, rest, err := pdu.DecodeShareControlHeader(c.logPdu, data)
	if err != nil {
		return 0, 0, nil, err
	}
	switch sc.PDUType & 0x000F {
	case pdu.TypeRedirect & 0x000F:
		return sc.PDUType, 0, nil, c.redirectError(rest, false)
	case pdu.TypeEnhancedRedirect & 0x000F:
		return sc.PDUType, 0, nil, c.redirectError(rest, true)
	case pdu.TypeData & 0x000F:
		// Read the inner Share Data header below.
	default:
		return sc.PDUType, 0, rest, nil
	}
	hdr, payload, err := pdu.DecodeShareDataHeader(c.logPdu, rest)
	if err != nil {
		return 0, 0, nil, err
	}
	payload = c.shareDataPayload(sc.TotalLength, hdr, payload)
	if hdr.PDUType2 == pdu.PDUType2SetErrorInfo && len(payload) >= 4 {
		if code := binary.LittleEndian.Uint32(payload); code != 0 {
			return 0, 0, nil, fmt.Errorf("%w: server error info: 0x%08X (%s)", ErrDisconnected, code, pdu.ErrorInfoName(code))
		}
	}
	return sc.PDUType, hdr.PDUType2, payload, nil
}

// shareDataPayload checks both wire lengths before expanding a compressed
// packet and its expanded length before allowing dispatch. All three lengths
// include the Share Control and Share Data headers (MS-RDPBCGR 2.2.8.1.1.1.2).
func (c *Client) shareDataPayload(total uint16, hdr pdu.ShareDataHeader, payload []byte) []byte {
	compressed := hdr.CompressedType&mppc.FlagCompressed != 0
	if compressed && (total != hdr.CompressedLength || int(total) != pdu.ShareDataOverhead+len(payload)) {
		c.mppcDecomp.Invalidate()
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "invalid compressed Share Data length",
			slog.Int("total", int(total)), slog.Int("compressed", int(hdr.CompressedLength)), slog.Int("payload", len(payload)))
		return nil
	}
	decoded, ok := c.bulkDecompress(c.logPdu, payload, hdr.CompressedType)
	if !ok {
		return nil
	}
	if compressed && int(hdr.UncompressedLength) != pdu.ShareDataOverhead+len(decoded) {
		c.mppcDecomp.Invalidate()
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "invalid expanded Share Data length",
			slog.Int("uncompressed", int(hdr.UncompressedLength)), slog.Int("payload", len(decoded)))
		return nil
	}
	return decoded
}
