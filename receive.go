package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/fastpath"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/mppc"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// receiveLoop reads server PDUs in a background goroutine and dispatches them.
// It uses readPacket to handle both TPKT (slow-path) and fast-path framing.
func (c *Client) receiveLoop() {
	defer func() {
		// During recovery the other handlers can live through the retry
		// delay. Stop capture as soon as the last dispatch finishes.
		loadHandler(c, &c.audinHandler).Stop()
		if c.receiveLoopDone != nil {
			close(c.receiveLoopDone)
		}
	}()
	done := c.readerDone
	for {
		pktType, actionByte, data, err := c.readPacket(done)
		if err != nil {
			c.handleDisconnect(err)
			return
		}

		switch pktType {
		case tpkt.PacketTPKT:
			err = c.handleSlowPathPacket(data)
		case tpkt.PacketFastPath:
			err = c.handleFastPathPDU(actionByte, data)
		}
		if err != nil {
			c.handleDisconnect(err)
			return
		}
	}
}

// handleSlowPathPacket dispatches the MCS PDU in an X.224 Data TPDU. It
// returns an error when the server ends the session; malformed packets
// are logged and skipped.
func (c *Client) handleSlowPathPacket(data []byte) error {
	mcsPayload, err := c.decodeMCS(data)
	if err != nil {
		if errors.Is(err, ErrDisconnected) {
			return err
		}
		c.logX224.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad X.224 DT", slog.Any("err", err))
		return nil
	}
	switch mcs.PDUType(mcsPayload) {
	case mcs.DomainMCSPDUSendDataIndication:
		channelID, userData, err := mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
		if err != nil {
			c.logMcs.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad MCS SDI", slog.Any("err", err))
			return nil
		}
		// Centralized security-layer decryption for ALL channels
		// (MS-RDPBCGR 5.3.6). The RC4 stream must be advanced for
		// every encrypted packet to stay in sync.
		userData = c.decryptSlowPath(userData)
		if channelID != c.ioChannelID {
			c.handleVirtualChannelData(channelID, userData)
			return nil
		}
		return c.handleSlowPathPDU(userData)
	default:
		c.logMcs.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: unhandled MCS PDU type", util.Hex2("type", mcs.PDUType(mcsPayload)))
	}
	return nil
}

// keepAliveLoop sends a RefreshRect PDU at half the HeartbeatTimeout for
// heartbeatLoop: some servers answer it, and every server's computer
// acknowledges it at the TCP level. The request covers one pixel and
// injects no input, which could for example trigger Sticky Keys.
func (c *Client) keepAliveLoop() {
	c.closeMu.Lock()
	done := c.done
	c.closeMu.Unlock()
	ticker := time.NewTicker(c.opts.HeartbeatTimeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if c.State() != StateConnected {
				return
			}
			_ = c.RefreshRect(0, 0, 0, 0)
		}
	}
}

// heartbeatLoop ends the connection when nothing has come from the server
// for longer than HeartbeatTimeout. A server can have nothing to say, as
// FreeRDP 3.33.1's shadow server while its screen stands still, so the
// connection stays while the other computer acknowledges what the client
// sends. Where the system does not tell, silence alone counts.
func (c *Client) heartbeatLoop() {
	c.closeMu.Lock()
	done, conn := c.done, c.conn
	c.closeMu.Unlock()
	ticker := time.NewTicker(c.opts.HeartbeatTimeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			last := time.Unix(0, c.lastReceived.Load())
			if time.Since(last) > c.opts.HeartbeatTimeout {
				if ago, ok := sinceAcknowledged(conn); ok && ago < c.opts.HeartbeatTimeout {
					continue
				}
				c.log.LogAttrs(context.Background(), slog.LevelWarn, "heartbeat timeout", slog.Duration("silence", time.Since(last)))
				c.handleDisconnect(ErrHeartbeatTimeout)
				return
			}
		}
	}
}

// waitForReceiver lets the old reader finish dispatching before the
// reconnect worker resets or closes the handlers. Close the socket first.
func (c *Client) waitForReceiver() {
	if c.receiveLoopDone != nil {
		<-c.receiveLoopDone
	}
}

// handleSlowPathPDU dispatches decrypted updates on the I/O channel.
// Return terminal events to the receive loop so it stops reading.
func (c *Client) handleSlowPathPDU(data []byte) error {
	if data == nil {
		return nil
	}
	control, kind, payload, err := c.decodeSharePDU(data)
	if err != nil {
		if errors.Is(err, ErrServerRedirect) || errors.Is(err, ErrDisconnected) {
			return err
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "receiveLoop: bad share PDU", slog.Any("err", err))
		return nil
	}
	if control&0x000F == pdu.TypeDeactivateAll&0x000F {
		return c.handleReactivation()
	}
	if payload == nil {
		return nil
	}
	c.dispatchShareData(kind, payload)
	return nil
}

// dispatchShareData handles the Share Data PDUs that draw, set the
// pointer or carry session information, on an active desktop and during
// finalization alike.
func (c *Client) dispatchShareData(kind uint8, payload []byte) {
	c.drawMu.Lock()
	defer c.drawMu.Unlock()
	switch kind {
	case pdu.PDUType2Update:
		c.handleUpdatePDU(payload)
	case pdu.PDUType2Pointer:
		c.handleSlowPathPointer(payload)
	case pdu.PDUType2SaveSessionInfo:
		c.handleSaveSessionInfo(payload)
	case pdu.PDUType2AutoReconnectStatus:
		c.logPdu.LogAttrs(context.Background(), slog.LevelWarn, "auto-reconnect using cookie failed")
	}
}

// handleUpdatePDU dispatches slow-path update PDU subtypes (bitmap,
// palette, etc.).
func (c *Client) handleUpdatePDU(data []byte) {
	if len(data) < 2 {
		return
	}
	updateType := binary.LittleEndian.Uint16(data[0:2])
	switch updateType {
	case pdu.UpdateBitmap:
		rects, err := pdu.DecodeBitmapUpdateData(data)
		if err != nil {
			c.logPdu.LogAttrs(context.Background(), slog.LevelError, "receiveLoop: bad bitmap update", slog.Any("err", err))
			return
		}
		c.processBitmapRects(rects)
	case pdu.UpdateOrders:
		// Slow-path order update: updateType(2) + pad(2) + numOrders(2) + pad(2) + orderData
		if len(data) < 8 {
			return
		}
		c.handleOrders(data, false)
	case pdu.UpdatePalette:
		// Palette update: updateType(2) + pad(2) + numColors(2) + pad(2) + RGB entries
		c.handlePaletteUpdate(data[2:])
	}
}

// handleFastPathPDU decodes and dispatches fast-path output updates,
// reassembling fragmented updates (FragFirst → FragNext* → FragLast).
// actionByte is the first byte of the fast-path PDU containing security flags
// in bits 6-7 (used for Standard RDP Security decryption).
func (c *Client) handleFastPathPDU(actionByte byte, data []byte) error {
	c.drawMu.Lock()
	defer c.drawMu.Unlock()
	// Fast-path encryption: secFlags in bits 6-7 of the action byte
	secFlags := (actionByte >> 6) & 0x03
	if secFlags != 0 && c.crypto != nil {
		var err error
		data, err = c.crypto.DecryptFastPath(data)
		if err != nil {
			c.discardFastPathPDU()
			c.logSec.LogAttrs(context.Background(), slog.LevelError, "fast-path decrypt error", slog.Any("err", err))
			return nil
		}
	}

	updates, err := fastpath.DecodeUpdates(c.logFp, data)
	if err != nil {
		c.discardFastPathPDU()
		c.logFp.LogAttrs(context.Background(), slog.LevelError, "fast-path decode error", slog.Any("err", err))
		return nil
	}

	// Wrap the entire PDU in a single paint so all updates are atomic.
	// Nested beginPaint/endPaint calls inside individual handlers are no-ops.
	c.stats.clock = &c.stats.updates
	defer c.countFragments()
	c.beginPaint()
	defer c.endPaint()

	for i := range updates {
		u := &updates[i]
		// MPPC bulk decompression (MS-RDPBCGR 3.1.8.4.1)
		if data, ok := c.bulkDecompress(c.logFp, u.Data, u.CompressionFlags); ok {
			if err := c.reassembleFastPath(u.Code, u.Frag, data); err != nil {
				return err
			}
		} else {
			c.fragBuf = c.fragBuf[:0]
		}
	}
	return nil
}

// discardFastPathPDU drops a pending update when the lost packet could
// contain both a continuation and changes to the shared MPPC history.
func (c *Client) discardFastPathPDU() {
	c.fragBuf = c.fragBuf[:0]
	c.mppcDecomp.Invalidate()
}

// bulkDecompress expands MPPC-compressed data (MS-RDPBCGR 3.1.8.4) and
// passes other data through. It reports false for RDP 6.0 and 6.1 bulk
// compression, which the client does not support, and for corrupt data:
// the caller must drop the PDU.
func (c *Client) bulkDecompress(log *slog.Logger, data []byte, flags uint8) ([]byte, bool) {
	if flags == 0 {
		return data, true
	}
	decompressed, err := c.mppcDecomp.Decompress(data, flags)
	if err != nil {
		if flags&0x0F > mppc.TypeRDP5 {
			log.LogAttrs(context.Background(), slog.LevelWarn, "unsupported bulk compression type", util.Hex2("ctype", flags))
			return nil, false
		}
		log.LogAttrs(context.Background(), slog.LevelError, "MPPC decompress error", slog.Any("err", err))
		return nil, false
	}
	if flags&mppc.FlagCompressed != 0 {
		log.LogAttrs(context.Background(), slog.LevelDebug, "MPPC decompressed",
			slog.Int("compressed", len(data)), slog.Int("decompressed", len(decompressed)))
	}
	return decompressed, true
}

// reassembleFastPath dispatches a complete fast-path update or collects
// its fragments, dropping an update that grows past maxFragReassembly.
func (c *Client) reassembleFastPath(code, frag byte, data []byte) error {
	switch frag {
	case fastpath.FragSingle:
		return c.dispatchFastPathUpdate(code, data)
	case fastpath.FragFirst:
		c.fragCode = code
		c.fragBuf = append(c.fragBuf[:0], data...)
		return nil
	}
	if len(c.fragBuf) == 0 {
		return nil // no FragFirst seen
	}
	if len(c.fragBuf)+len(data) > maxFragReassembly {
		c.logFp.LogAttrs(context.Background(), slog.LevelWarn, "fast-path fragment reassembly exceeds limit, dropping",
			slog.Int("len", len(c.fragBuf)+len(data)))
		c.fragBuf = c.fragBuf[:0]
		return nil
	}
	c.fragBuf = append(c.fragBuf, data...)
	if frag == fastpath.FragLast {
		err := c.dispatchFastPathUpdate(c.fragCode, c.fragBuf)
		c.fragBuf = c.fragBuf[:0]
		return err
	}
	return nil
}

// dispatchFastPathUpdate routes a complete (or reassembled) fast-path update
// to the appropriate handler by update code.
func (c *Client) dispatchFastPathUpdate(code byte, data []byte) error {
	c.logFp.LogAttrs(context.Background(), slog.LevelDebug, "fast-path update", util.Hex2("code", code), slog.Int("len", len(data)))
	switch code {
	case fastpath.UpdateBitmap:
		c.handleFastPathBitmap(data)
	case fastpath.UpdateOrders:
		c.handleOrders(data, true)
	case fastpath.UpdatePtrNull:
		c.handlePointerNull()
	case fastpath.UpdatePtrDefault:
		c.handlePointerDefault()
	case fastpath.UpdatePtrColor:
		c.handlePointerColor(data)
	case fastpath.UpdatePtrNew:
		c.handlePointerNew(data)
	case fastpath.UpdatePtrLarge:
		c.handlePointerLarge(data)
	case fastpath.UpdatePtrCached:
		c.handlePointerCached(data)
	case fastpath.UpdateSurfCmds:
		return c.handleSurfaceCommands(data)
	case fastpath.UpdatePalette:
		// Fast-path palette: skip 2 padding bytes, then palette data
		if len(data) > 2 {
			c.handlePaletteUpdate(data[2:])
		}
	case fastpath.UpdatePtrPosition:
		// Pointer position update — we don't track server-side cursor position
	case fastpath.UpdateSynchronize:
		// Synchronize — no action needed
	}
	return nil
}
