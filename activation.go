package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/caps"
	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// finalizeConnection prepares the drawing state at the size the
// capabilities exchange agreed, then runs finalization. The server may
// draw as soon as it has the Font List, before the Font Map that ends
// finalization, so the framebuffer and caches must exist by then.
func (c *Client) finalizeConnection() error {
	framebuf := NewFramebuffer(int(c.opts.Width), int(c.opts.Height))
	c.framebufMu.Lock()
	c.framebuf = framebuf
	c.framebufMu.Unlock()
	c.bitmapCache.Init([orders.NumBitmapCaches]int{600, 600, 2048, 4096, 2048})
	c.desktopSaveBuf = new(orders.DesktopSaveCache)
	if err := c.handleFinalization(); err != nil {
		return err
	}
	// A server that gave another size than the one requested tells the
	// viewer, as a reactivation does.
	if fn := loadCallback(c, &c.onResize); fn != nil && c.desktopChanged {
		fn(int(c.opts.Width), int(c.opts.Height))
	}
	return nil
}

// handleCapabilitiesExchange reads the server's Demand Active PDU and
// responds with a Confirm Active PDU containing our capability sets.
// readDecryptedPDU handles the security header for Standard RDP Security.
func (c *Client) handleCapabilitiesExchange() error {
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "waiting for Demand Active PDU")

	channelID, userData, err := c.readDecryptedPDU()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	if channelID != c.ioChannelID {
		return fmt.Errorf("%w: demand active on unexpected channel %d (expected %d)",
			ErrCapabilitiesFailed, channelID, c.ioChannelID)
	}

	control, _, rest, err := c.decodeSharePDU(userData)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	if control != pdu.TypeDemandActive {
		return fmt.Errorf("%w: expected Demand Active (0x%04X), got 0x%04X",
			ErrCapabilitiesFailed, pdu.TypeDemandActive, control)
	}

	da, err := pdu.DecodeDemandActive(c.logPdu, rest)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	sets, err := caps.DecodeCapabilitySets(c.logPdu, da.CapabilitySets, da.NumberCapabilities)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCapabilitiesFailed, err)
	}

	c.shareID.Store(da.ShareID)
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "Demand Active", util.Hex8("shareID", da.ShareID), slog.Int("serverCaps", int(da.NumberCapabilities)))
	c.serverCaps = 0
	c.serverInputFlags.Store(0)
	c.desktopChanged = false
	for _, set := range sets {
		c.applyServerCapability(set)
	}
	return c.sendConfirmActive()
}

// applyServerCapability records the server's offer for Confirm Active
// and updates the color depth used to decode incoming bitmaps.
func (c *Client) applyServerCapability(set caps.CapabilitySet) {
	if set.Type < 32 {
		c.serverCaps |= 1 << set.Type
	}
	payload := set.Payload
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server capability", util.Hex4("type", set.Type), slog.Int("payloadLen", len(payload)))
	switch set.Type {
	case caps.TypeBitmap:
		c.applyServerBitmap(payload)
	case caps.TypeSurfaceCommands:
		if len(payload) >= 4 {
			flags := binary.LittleEndian.Uint32(payload)
			c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "surface command flags", util.Hex8("cmdFlags", flags))
		}
	case caps.TypeBitmapCodecs:
		c.logBitmapCodecs(payload)
	case caps.TypeInput:
		if len(payload) >= 2 {
			flags := binary.LittleEndian.Uint16(payload)
			c.serverInputFlags.Store(uint32(flags))
			c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server input flags", util.Hex4("inputFlags", flags))
		}
	}
}

// applyServerBitmap takes the color depth from the server's Bitmap
// capability (MS-RDPBCGR 2.2.7.1.2) and its desktop size, which Confirm
// Active then echoes and the framebuffer takes. When the graphics
// pipeline is open, its ResetGraphics sets the size instead.
func (c *Client) applyServerBitmap(payload []byte) {
	if len(payload) >= 2 {
		bpp := int(binary.LittleEndian.Uint16(payload))
		switch bpp {
		case 8, 15, 16, 24, 32:
			c.serverBpp = bpp
		}
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "server bitmap depth", slog.Int("bpp", bpp))
	}
	if len(payload) < 12 || loadHandler(c, &c.egfxHandler) != nil {
		return
	}
	w, h := binary.LittleEndian.Uint16(payload[8:]), binary.LittleEndian.Uint16(payload[10:])
	if w == 0 || h == 0 || w == c.opts.Width && h == c.opts.Height {
		return
	}
	c.logPdu.LogAttrs(context.Background(), slog.LevelInfo, "server desktop size",
		slog.Int("width", int(w)), slog.Int("height", int(h)),
		slog.Int("requestedWidth", int(c.opts.Width)), slog.Int("requestedHeight", int(c.opts.Height)))
	c.opts.Width, c.opts.Height = w, h
	c.desktopChanged = true
}

// logBitmapCodecs walks the variable-length codec descriptors.
func (c *Client) logBitmapCodecs(payload []byte) {
	if len(payload) == 0 {
		return
	}
	count := int(payload[0])
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "bitmap codecs", slog.Int("count", count))
	payload = payload[1:]
	for i := 0; i < count && len(payload) >= 19; i++ {
		propLen := int(binary.LittleEndian.Uint16(payload[17:]))
		c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "bitmap codec",
			slog.Int("index", i), util.Bytes("guid", payload[:16]),
			slog.Int("codecID", int(payload[16])), slog.Int("propLen", propLen))
		if propLen > len(payload)-19 {
			return
		}
		payload = payload[19+propLen:]
	}
}

// sendConfirmActive sends client capabilities during initial setup
// and reactivation from the receive loop.
func (c *Client) sendConfirmActive() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	soundBeeps := c.opts.AudioOut != nil || c.opts.RemoteAudio
	capsData, capsCount := caps.BuildConfirmCapabilities(
		c.opts.Width, c.opts.Height, c.opts.Depth, c.opts.GFX, c.serverCaps, soundBeeps)

	ca := &pdu.ConfirmActive{
		ShareID:            c.shareID.Load(),
		SourceDescriptor:   []byte("MSTSC\x00"),
		NumberCapabilities: capsCount,
		CapabilitySets:     capsData,
	}

	pduData := pdu.EncodeConfirmActive(ca, c.userChannelID)
	if pduData == nil {
		return fmt.Errorf("%w: Confirm Active PDU too large", ErrCapabilitiesFailed)
	}

	// Encrypt if using Standard RDP Security
	if c.crypto != nil {
		pduData = c.crypto.Encrypt(pduData, sec.Encrypt)
	}

	// Wrap: MCS Send Data Request → X.224 DT → TPKT
	if err := c.writeMCSData(c.ioChannelID, pduData); err != nil {
		return fmt.Errorf("%w: failed to send Confirm Active: %w", ErrCapabilitiesFailed, err)
	}

	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "sent Confirm Active", slog.Int("capabilitySets", int(capsCount)))
	return nil
}

// finalizationReads bounds how many I/O-channel PDUs each finalization
// step reads while it waits for its reply.
const finalizationReads = 10

// finalizationChannelReads bounds virtual channel PDUs per finalization
// step so channel traffic does not exhaust finalizationReads while a
// peer that never finishes finalization still fails cleanly.
const finalizationChannelReads = 1024

// handleFinalization runs connection finalization (MS-RDPBCGR 1.3.1.1):
//  1. Send Synchronize, Control Cooperate and Control Request Control.
//  2. Wait for the server's Synchronize and a Control PDU.
//  3. Send an Input Synchronize event, then the Font List.
//  4. Wait for the Font Map.
func (c *Client) handleFinalization() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection finalization")
	for _, step := range []struct {
		name     string
		pduType2 uint8
		data     []byte
	}{
		{"synchronize", pdu.PDUType2Synchronize, pdu.EncodeSynchronize(c.userChannelID)},
		{"control cooperate", pdu.PDUType2Control, pdu.EncodeControl(pdu.ControlCooperate)},
		{"control request", pdu.PDUType2Control, pdu.EncodeControl(pdu.ControlRequestControl)},
	} {
		if err := c.sendDataPDU(step.pduType2, step.data); err != nil {
			return fmt.Errorf("%w: sending %s: %w", ErrFinalizationFailed, step.name, err)
		}
	}
	var gotSync, gotControl bool
	err := c.awaitFinalization("the server's Synchronize and Control", func(pduType2 uint8) bool {
		gotSync = gotSync || pduType2 == pdu.PDUType2Synchronize
		gotControl = gotControl || pduType2 == pdu.PDUType2Control
		return gotSync && gotControl
	})
	if err != nil {
		return err
	}
	// The session's toggle keys start off; a viewer sends its own with
	// SendLockKeys once connected.
	if err := c.sendSync(0); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "failed to send input synchronize", slog.Any("err", err))
	}
	if err := c.sendDataPDU(pdu.PDUType2FontList, pdu.EncodeFontList()); err != nil {
		return fmt.Errorf("%w: sending font list: %w", ErrFinalizationFailed, err)
	}
	err = c.awaitFinalization("the Font Map", func(pduType2 uint8) bool {
		return pduType2 == pdu.PDUType2FontMap
	})
	if err != nil {
		return err
	}
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "finalization complete")
	return nil
}

// awaitFinalization reads server PDUs until done reports that the reply
// named by step has arrived, allowing up to finalizationReads I/O-channel
// PDUs and up to finalizationChannelReads virtual channel PDUs.
func (c *Client) awaitFinalization(step string, done func(pduType2 uint8) bool) error {
	var shareReads, channelReads int
	for shareReads < finalizationReads {
		pduType2, isChannel, err := c.readFinalizationPDU()
		if err != nil {
			return fmt.Errorf("%w: waiting for %s: %w", ErrFinalizationFailed, step, err)
		}
		if isChannel {
			channelReads++
			if channelReads > finalizationChannelReads {
				break
			}
			continue
		}
		shareReads++
		if done(pduType2) {
			return nil
		}
	}
	return fmt.Errorf("%w: did not receive %s", ErrFinalizationFailed, step)
}

// readFinalizationPDU reads one server PDU and returns its Share Data
// type and whether it arrived on a virtual channel. Virtual channel data
// goes to its handler and returns (0, true, nil); drawing and other
// Share Data PDUs are dispatched as on an active desktop, in the order
// they arrive. A Set Error Info PDU with a nonzero code is an error. The
// type is read from the uncompressed header, so it is known even when
// the payload uses bulk compression that the client cannot expand.
func (c *Client) readFinalizationPDU() (uint8, bool, error) {
	channelID, userData, err := c.readDecryptedPDU()
	if err != nil {
		return 0, false, err
	}
	if channelID != c.ioChannelID {
		c.handleVirtualChannelData(channelID, userData)
		return 0, true, nil
	}
	_, kind, payload, err := c.decodeSharePDU(userData)
	c.logPdu.LogAttrs(context.Background(), slog.LevelDebug, "finalization PDU", slog.Int("pduType2", int(kind)))
	if err == nil && payload != nil {
		c.dispatchShareData(kind, payload)
	}
	return kind, false, err
}

// handleReactivation handles server deactivation/reactivation.
// The server sends Deactivate All then a new Demand Active in several
// cases: RDPEDISP resize, login completion on legacy servers (Win2003),
// capability renegotiation.
// We re-run capabilities exchange + finalization without disconnecting
// (MS-RDPBCGR 1.3.1.3 Deactivation-Reactivation Sequence).
func (c *Client) handleReactivation() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "reactivation: waiting for new Demand Active")

	// Reset the order state, then read the new Demand Active, which can
	// give another desktop size.
	c.orderState = orders.InitialState()
	if err := c.handleCapabilitiesExchange(); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "reactivation: capabilities exchange failed", slog.Any("err", err))
		return err
	}

	// Resize before finalization: readDecryptedPDU draws the new desktop
	// (taskbar, icons and so on) while it runs, and resizing afterwards
	// would clear what the server drew, which it does not resend.
	c.framebufMu.Lock()
	if c.framebuf != nil {
		c.framebuf.Resize(int(c.opts.Width), int(c.opts.Height))
	}
	c.framebufMu.Unlock()

	if err := c.handleFinalization(); err != nil {
		c.log.LogAttrs(context.Background(), slog.LevelError, "reactivation: finalization failed", slog.Any("err", err))
		return err
	}
	// Viewers hear of the size once the new share is complete, so a
	// refresh they ask for goes to it.
	if fn := loadCallback(c, &c.onResize); fn != nil {
		fn(int(c.opts.Width), int(c.opts.Height))
	}

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "reactivation complete", slog.Int("width", int(c.opts.Width)), slog.Int("height", int(c.opts.Height)))
	return nil
}
