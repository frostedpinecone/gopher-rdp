// Package dvc implements the Dynamic Virtual Channel (DRDYNVC) protocol
// (MS-RDPEDYC), which multiplexes dynamic channels over the "drdynvc"
// static virtual channel.
package dvc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// DRDYNVC command constants (bits 7-4 of the header byte).
const (
	CmdCreate    byte = 0x01
	CmdDataFirst byte = 0x02
	CmdData      byte = 0x03
	CmdClose     byte = 0x04
	CmdCaps      byte = 0x05
)

// DynChannel represents an open dynamic virtual channel.
type DynChannel struct {
	ID      uint32
	Name    string
	handler func([]byte) // called with complete reassembled data
	onOpen  func()       // called after create response is sent
	onClose func()       // called when the server closes the channel
	// Reassembly state for DataFirst/Data sequences
	reassemBuf   []byte
	reassemTotal int
	rejected     bool // set by Reject() to refuse channel creation
}

// Handler manages DRDYNVC protocol state on the "drdynvc" static channel.
type Handler struct {
	sendMu        sync.Mutex         // keep fragments of an outgoing message together
	mu            sync.Mutex         // guard channel registration and removal
	sendFn        func([]byte) error // sends on the drdynvc static channel
	log           *slog.Logger
	channels      map[uint32]*DynChannel            // open dynamic channels by ID
	version       uint16                            // server caps version
	maxPDUPayload int                               // max bytes per SVC chunk (0 = 1600 default)
	onChannel     func(name string, ch *DynChannel) // callback when server opens a channel
}

// NewHandler creates a DRDYNVC handler.
// sendFn is called to write data to the "drdynvc" static virtual channel.
// maxPDUPayload is the maximum SVC chunk payload size (typically 1600);
// DVC messages larger than this are fragmented using CmdDataFirst/CmdData.
func NewHandler(sendFn func([]byte) error, log *slog.Logger, maxPDUPayload int) *Handler {
	if maxPDUPayload <= 0 {
		maxPDUPayload = 1600
	}
	return &Handler{
		sendFn:        sendFn,
		log:           log,
		channels:      make(map[uint32]*DynChannel),
		maxPDUPayload: maxPDUPayload,
	}
}

// OnChannel registers the callback for server-created channels. A request
// for an ID still in use is refused before this callback runs.
func (h *Handler) OnChannel(fn func(name string, ch *DynChannel)) {
	h.onChannel = fn
}

// SetHandler registers a callback for complete messages. Copy any bytes
// needed after the callback returns.
func (ch *DynChannel) SetHandler(fn func([]byte)) {
	ch.handler = fn
}

// OnOpen sets a callback that fires after the DVC Create Response is sent.
// Use this to send initial data (e.g. CAPS_ADVERTISE) that the server will
// only accept after acknowledging the channel.
func (ch *DynChannel) OnOpen(fn func()) {
	ch.onOpen = fn
}

// OnClose sets a callback that fires when the server closes this channel.
func (ch *DynChannel) OnClose(fn func()) {
	ch.onClose = fn
}

// Reject marks this channel to be rejected during creation.
// Call it from OnChannel to refuse unsupported channels.
func (ch *DynChannel) Reject() {
	ch.rejected = true
}

// Partial reports whether the rest of a message is still to come. Call it
// from the reader that calls ProcessPDU.
func (ch *DynChannel) Partial() bool {
	return ch.reassemTotal > 0
}

// ProcessPDU handles a complete PDU received on the drdynvc static channel.
// Call it in wire order from one reader. Sends may run concurrently. It
// returns the open channel that the PDU's data was for, if any.
func (h *Handler) ProcessPDU(data []byte) *DynChannel {
	if len(data) < 1 {
		return nil
	}
	cmd := data[0] >> 4
	if cmd == CmdCaps {
		h.handleCaps(data)
		return nil
	}
	cbID := data[0] & 3
	id, n := getChannelID(data[1:], cbID)
	if n == 0 {
		return nil
	}
	payload := data[1+n:]
	switch cmd {
	case CmdCreate:
		h.handleCreate(id, cbID, payload)
	case CmdData, CmdDataFirst:
		h.mu.Lock()
		ch := h.channels[id]
		h.mu.Unlock()
		if ch == nil {
			h.log.LogAttrs(context.Background(), slog.LevelWarn, "data for unknown channel", slog.Uint64("id", uint64(id)))
			return nil
		}
		ch.receive(payload, cmd == CmdDataFirst, (data[0]>>2)&3)
		return ch
	case CmdClose:
		ch := h.removeChannel(id)
		if ch != nil && ch.onClose != nil {
			ch.onClose()
		}
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown command", util.Hex2("cmd", cmd))
	}
	return nil
}

// ErrChannelClosed reports a send on a channel the server has closed, or
// whose ID now belongs to another channel.
var ErrChannelClosed = errors.New("dvc: channel closed")

// SendData sends data on a dynamic channel.
// If the DVC PDU exceeds the SVC chunk size, it uses CmdDataFirst/CmdData
// fragmentation so each SVC PDU contains a single complete chunk.
func (h *Handler) SendData(channelID uint32, data []byte) error {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	return h.sendLocked(channelID, data)
}

// SendOn sends data on ch while ch is still the open channel with its ID,
// and returns [ErrChannelClosed] otherwise. It checks under the send lock,
// which a Create Response also takes, so a sender holding a closed
// channel cannot write to a later channel that reuses the ID.
func (h *Handler) SendOn(ch *DynChannel, data []byte) error {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	h.mu.Lock()
	open := h.channels[ch.ID] == ch
	h.mu.Unlock()
	if !open {
		return ErrChannelClosed
	}
	return h.sendLocked(ch.ID, data)
}

// sendLocked writes data on channelID in as many chunks as it needs. The
// caller holds sendMu.
func (h *Handler) sendLocked(channelID uint32, data []byte) error {
	size := len(data)
	if int64(size) > math.MaxUint32 {
		return fmt.Errorf("dvc: message too large: %d bytes", size)
	}
	cbID := cbIDSize(channelID)
	header := 1 + channelIDLen(cbID)
	chunk := h.maxPDUPayload - header

	if size > chunk {
		// The first fragment also carries the full message length.
		total := uint32(size)
		sp := cbIDSize(total)
		first := chunk - channelIDLen(sp)
		if first < 0 {
			return fmt.Errorf("dvc: chunk size %d cannot hold fragment header", h.maxPDUPayload)
		}
		buf := make([]byte, h.maxPDUPayload)
		buf[0] = CmdDataFirst<<4 | sp<<2 | cbID
		putChannelID(buf[1:], cbID, channelID)
		off := header + putChannelID(buf[header:], sp, total)
		copy(buf[off:], data[:first])
		if err := h.sendFn(buf); err != nil {
			return err
		}
		data = data[first:]
	}

	// An unfragmented message, including an empty one, uses CmdData too.
	for {
		n := min(len(data), chunk)
		buf := make([]byte, header+n)
		buf[0] = CmdData<<4 | cbID
		putChannelID(buf[1:], cbID, channelID)
		copy(buf[header:], data[:n])
		if err := h.sendFn(buf); err != nil {
			return err
		}
		data = data[n:]
		if len(data) == 0 {
			return nil
		}
	}
}

// handleCaps records the offered version and replies with our highest match.
func (h *Handler) handleCaps(data []byte) {
	// DYNVC_CAPS_VERSION PDU: hdr(1) + pad(1) + version(2) + [prio charge count...]
	if len(data) < 4 {
		return
	}
	serverVersion := binary.LittleEndian.Uint16(data[2:4])
	h.mu.Lock()
	h.version = serverVersion
	h.mu.Unlock()
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "server caps", slog.Int("version", int(serverVersion)))

	// Respond with client caps (version 1 is always compatible)
	clientVersion := min(serverVersion, 3)
	resp := make([]byte, 4)
	resp[0] = (CmdCaps << 4) // Sp=0, cbID=0
	resp[1] = 0              // pad
	binary.LittleEndian.PutUint16(resp[2:4], clientVersion)
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if err := h.sendFn(resp); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send caps response", slog.Any("err", err))
	}
}

// handleCreate confirms registration before notifying the open callback.
func (h *Handler) handleCreate(id uint32, cbID byte, payload []byte) {
	end := bytes.IndexByte(payload, 0)
	if end <= 0 {
		return
	}
	ch := &DynChannel{ID: id, Name: string(payload[:end])}
	// Only the reader creates channels. A concurrent local close can
	// free an ID but cannot claim one while setup runs. Leave both locks
	// free for callbacks and serialize registration with CloseChannel
	// under sendMu below.
	h.mu.Lock()
	inUse := h.channels[id] != nil
	h.mu.Unlock()
	if inUse {
		ch.Reject()
	} else if h.onChannel != nil {
		h.onChannel(ch.Name, ch)
	}

	resp := make([]byte, 1+channelIDLen(cbID)+4)
	resp[0] = CmdCreate<<4 | cbID
	off := 1 + putChannelID(resp[1:], cbID, id)
	if ch.rejected {
		binary.LittleEndian.PutUint32(resp[off:], 0xC0000001) // STATUS_UNSUCCESSFUL
	}

	h.sendMu.Lock()
	err := h.sendFn(resp)
	if err == nil && !ch.rejected {
		h.mu.Lock()
		h.channels[id] = ch
		h.mu.Unlock()
	}
	h.sendMu.Unlock()
	if err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "failed to send create response", slog.Any("err", err))
		return
	}
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "channel create response", slog.String("name", ch.Name),
		slog.Uint64("id", uint64(id)), slog.Bool("accepted", !ch.rejected))
	if !ch.rejected && ch.onOpen != nil {
		ch.onOpen()
	}
}

// maxDVCReassembly limits the declared length of a fragmented message.
const maxDVCReassembly = 64 << 20

// receive hands off only complete messages. A new first fragment replaces
// any partial message, even if its length field turns out to be invalid.
func (ch *DynChannel) receive(payload []byte, first bool, sp byte) {
	if first {
		ch.reassemBuf = ch.reassemBuf[:0]
		ch.reassemTotal = 0
		total, n := getChannelID(payload, sp)
		if n == 0 || total > maxDVCReassembly {
			return
		}
		ch.reassemTotal = int(total)
		payload = payload[n:]
	}
	if first || ch.reassemTotal > 0 {
		remaining := ch.reassemTotal - len(ch.reassemBuf)
		if len(payload) > remaining {
			ch.reassemBuf = ch.reassemBuf[:0]
			ch.reassemTotal = 0
			return
		}
		ch.reassemBuf = append(ch.reassemBuf, payload...)
		if len(payload) < remaining {
			return
		}
		payload = ch.reassemBuf
		ch.reassemBuf = ch.reassemBuf[:0]
		ch.reassemTotal = 0
	}
	if ch.handler != nil {
		ch.handler(payload)
	}
}

// CloseChannel removes a channel and sends CmdClose. Only server-initiated
// closes trigger the channel's OnClose callback.
func (h *Handler) CloseChannel(channelID uint32) error {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	if h.removeChannel(channelID) == nil {
		return nil
	}

	cbID := cbIDSize(channelID)
	buf := make([]byte, 1+channelIDLen(cbID))
	buf[0] = CmdClose<<4 | cbID
	putChannelID(buf[1:], cbID, channelID)
	return h.sendFn(buf)
}

// removeChannel gives the first closer ownership of the channel.
func (h *Handler) removeChannel(id uint32) *DynChannel {
	h.mu.Lock()
	ch := h.channels[id]
	delete(h.channels, id)
	h.mu.Unlock()
	if ch != nil {
		h.log.LogAttrs(context.Background(), slog.LevelInfo, "channel closed", slog.String("name", ch.Name), slog.Uint64("id", uint64(id)))
	}
	return ch
}

// cbIDSize returns the cbID field value (0, 1, or 2) for a channel ID.
func cbIDSize(id uint32) byte {
	if id <= 0xFF {
		return 0
	}
	if id <= 0xFFFF {
		return 1
	}
	return 2
}

// channelIDLen returns the byte length for a cbID field value.
func channelIDLen(cbID byte) int {
	switch cbID {
	case 0:
		return 1
	case 1:
		return 2
	case 2:
		return 4
	}
	return 0
}

// getChannelID reads a variable-length channel ID from data.
func getChannelID(data []byte, cbID byte) (uint32, int) {
	switch cbID {
	case 0:
		if len(data) < 1 {
			return 0, 0
		}
		return uint32(data[0]), 1
	case 1:
		if len(data) < 2 {
			return 0, 0
		}
		return uint32(binary.LittleEndian.Uint16(data[:2])), 2
	case 2:
		if len(data) < 4 {
			return 0, 0
		}
		return binary.LittleEndian.Uint32(data[:4]), 4
	}
	return 0, 0
}

// putChannelID writes a variable-length channel ID. Returns bytes written.
func putChannelID(buf []byte, cbID byte, id uint32) int {
	if len(buf) < channelIDLen(cbID) {
		return 0
	}
	switch cbID {
	case 0:
		if id > math.MaxUint8 {
			return 0
		}
		buf[0] = byte(id)
		return 1
	case 1:
		if id > math.MaxUint16 {
			return 0
		}
		binary.LittleEndian.PutUint16(buf[:2], uint16(id))
		return 2
	case 2:
		binary.LittleEndian.PutUint32(buf[:4], id)
		return 4
	}
	return 0
}

// Version returns the server's advertised DRDYNVC protocol version.
func (h *Handler) Version() uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.version
}

// String returns a description of the handler state.
func (h *Handler) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fmt.Sprintf("DVC(version=%d, channels=%d)", h.version, len(h.channels))
}
