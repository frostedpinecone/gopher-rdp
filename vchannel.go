package rdp

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"

	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// registerChannelHandler registers a handler for a named static virtual
// channel. The handler receives the channel ID and the payload after
// its CHANNEL_PDU_HEADER.
func (c *Client) registerChannelHandler(name string, handler func(uint16, []byte)) {
	if c.channelHandlers == nil {
		c.channelHandlers = make(map[string]func(uint16, []byte))
	}
	c.channelHandlers[name] = handler
}

// handleVirtualChannelData delivers a static virtual channel message to
// the channel's handler once all its chunks have arrived. Each chunk
// starts with a CHANNEL_PDU_HEADER (MS-RDPBCGR 2.2.6.1.1): the message's
// total length and the chunk's flags. decryptSlowPath has already
// decrypted the data.
func (c *Client) handleVirtualChannelData(channelID uint16, data []byte) {
	// Unless a dynamic channel's handler counts it first.
	defer c.stats.count(&c.stats.other)
	name := c.channelMap[channelID]
	if name == "" {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC data on unmapped channel", slog.Int("channelID", int(channelID)), slog.Int("bytes", len(data)))
		return
	}
	handler := c.channelHandlers[name]
	if handler == nil {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC data but no handler registered", slog.String("channel", name), slog.Int("channelID", int(channelID)))
		return
	}
	if len(data) < 8 {
		return
	}
	total, flags := binary.LittleEndian.Uint32(data[0:4]), binary.LittleEndian.Uint32(data[4:8])
	if message, ok := c.reassemble(channelID, name, total, flags, data[8:]); ok {
		handler(channelID, message)
	}
}

// Limits on unfinished static virtual channel messages, counted by the
// total length each declares.
const (
	maxChannelMessage = 64 << 20  // one message
	maxChannelPending = 256 << 20 // all channels together
)

// channelMessage collects the chunks of one static virtual channel
// message, up to the total length its first chunk declares.
type channelMessage struct {
	data  []byte
	total int
}

// reassemble adds a chunk to its channel's message and returns the
// message once the last chunk arrives. A first chunk starts a new
// message; a message that grows past its declared length is dropped.
func (c *Client) reassemble(channelID uint16, name string, total, flags uint32, chunk []byte) ([]byte, bool) {
	const (
		channelFlagFirst uint32 = 0x00000001
		channelFlagLast  uint32 = 0x00000002
	)
	first, last := flags&channelFlagFirst != 0, flags&channelFlagLast != 0
	if first {
		c.dropMessage(channelID)
		if last {
			return chunk, true
		}
		c.startMessage(channelID, name, total, chunk)
		return nil, false
	}
	m, ok := c.vcReassembly[channelID]
	if !ok {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC chunk without FIRST, dropping", slog.String("channel", name), util.Hex8("flags", flags))
		return nil, false
	}
	if len(m.data)+len(chunk) > m.total {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC message exceeds its declared length, dropping",
			slog.String("channel", name), slog.Int("totalLen", m.total))
		c.dropMessage(channelID)
		return nil, false
	}
	m.data = append(m.data, chunk...)
	if !last {
		c.vcReassembly[channelID] = m
		return nil, false
	}
	c.dropMessage(channelID)
	return m.data, true
}

// startMessage begins a message of total bytes when it fits the limits
// for one message and for all unfinished messages together.
func (c *Client) startMessage(channelID uint16, name string, total uint32, chunk []byte) {
	if total > maxChannelMessage || c.vcReassemblyTotal+int(total) > maxChannelPending {
		c.log.LogAttrs(context.Background(), slog.LevelWarn, "VC message too large, dropping",
			slog.String("channel", name), slog.Int("pending", c.vcReassemblyTotal), slog.Int("totalLen", int(total)))
		return
	}
	if c.vcReassembly == nil {
		c.vcReassembly = make(map[uint16]channelMessage)
	}
	// Reserve no more than the chunk needs: the declared length is the
	// server's claim, and the data grows as it arrives.
	c.vcReassembly[channelID] = channelMessage{data: slices.Clone(chunk), total: int(total)}
	c.vcReassemblyTotal += int(total)
}

// dropMessage discards the channel's unfinished message, if any.
func (c *Client) dropMessage(channelID uint16) {
	if m, ok := c.vcReassembly[channelID]; ok {
		c.vcReassemblyTotal -= m.total
		delete(c.vcReassembly, channelID)
	}
}

// vcChunkSize is the maximum virtual channel chunk size (MS-RDPBCGR 2.2.1.3.2).
// Larger messages span multiple CHANNEL_PDU_HEADER packets.
const vcChunkSize = 1600

// maxFragReassembly bounds fast-path data pending a final fragment.
const maxFragReassembly = 64 * 1024 * 1024 // 64 MB

// staticChannelID looks up an assigned channel or returns zero.
func (c *Client) staticChannelID(name string) uint16 {
	for id, assigned := range c.channelMap {
		if assigned == name {
			return id
		}
	}
	return 0
}

// errConnectionReplaced stops a channel message that belongs to an
// earlier connection than the current one.
var errConnectionReplaced = fmt.Errorf("%w: the message is for an earlier connection", ErrNotConnected)

// sendChannelData sends data on a named static virtual channel.
func (c *Client) sendChannelData(name string, data []byte) error {
	return c.sendChannelMessage(name, data, nil)
}

// sendChannelMessage sends data on a named static virtual channel in
// chunks of at most vcChunkSize bytes. It takes writeMu for one chunk at
// a time, so that an input event or another channel's chunk can go out
// between two of them: behind a megabyte of a redirected drive's file, on
// a slow connection, a key otherwise waits for a third of a second. One
// message of a channel goes out at a time, since the server puts a
// channel's chunks together in the order they arrive. A message that a
// reconnect overtakes stops, since the rest of it would begin in the
// middle of a message on the new connection. current, if set, says
// before each chunk whether the sender still belongs to the connection.
func (c *Client) sendChannelMessage(name string, data []byte, current func() bool) error {
	size := len(data)
	if size > min(math.MaxInt, math.MaxUint32) {
		return fmt.Errorf("channel message too large: %d bytes", size)
	}
	order := c.channelOrder(name)
	order.Lock()
	defer order.Unlock()

	c.writeMu.Lock()
	connection, known := c.ended, c.staticChannelID(name) != 0
	c.writeMu.Unlock()
	if !known {
		return fmt.Errorf("channel %q not found", name)
	}
	for off := 0; off < size; {
		end := off + min(vcChunkSize, size-off)
		c.writeMu.Lock()
		err := errConnectionReplaced
		if c.ended == connection && (current == nil || current()) {
			err = c.writeChannelChunk(name, data[off:end], uint32(size), off == 0, end == size)
		}
		c.writeMu.Unlock()
		if err != nil {
			return err
		}
		off = end
	}
	return nil
}

// channelOrder returns the lock that orders the messages of a static
// channel.
func (c *Client) channelOrder(name string) *sync.Mutex {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	if c.sendOrder == nil {
		c.sendOrder = make(map[string]*sync.Mutex)
	}
	order := c.sendOrder[name]
	if order == nil {
		order = new(sync.Mutex)
		c.sendOrder[name] = order
	}
	return order
}

// writeChannelChunk writes one chunk of a message of total bytes to a
// named static virtual channel. It prepends CHANNEL_PDU_HEADER and wraps
// the chunk in MCS, X.224 and TPKT. The caller holds writeMu.
func (c *Client) writeChannelChunk(name string, chunk []byte, total uint32, first, last bool) error {
	channelID := c.staticChannelID(name)
	if channelID == 0 {
		return fmt.Errorf("channel %q not found", name)
	}
	const (
		channelFlagFirst        uint32 = 0x00000001
		channelFlagLast         uint32 = 0x00000002
		channelFlagShowProtocol uint32 = 0x00000010
	)
	var flags uint32
	if first {
		flags |= channelFlagFirst
	}
	if last {
		flags |= channelFlagLast
	}
	if c.channelOpts[channelID]&mcs.ChannelOptionShowProtocol != 0 {
		flags |= channelFlagShowProtocol
	}

	// CHANNEL_PDU_HEADER: totalLength(4) + flags(4) + chunk
	pdu := make([]byte, 8+len(chunk))
	binary.LittleEndian.PutUint32(pdu[0:4], total)
	binary.LittleEndian.PutUint32(pdu[4:8], flags)
	copy(pdu[8:], chunk)
	if c.crypto != nil {
		pdu = c.crypto.Encrypt(pdu, sec.Encrypt)
	}
	return c.writeMCSData(channelID, pdu)
}
