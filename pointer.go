package rdp

import (
	"context"
	"encoding/binary"
	"log/slog"
	"sync"

	"github.com/frostedpinecone/gopher-rdp/protocol/pointer"
)

// Pointer update types for PointerUpdate.Type
const (
	PointerNull    byte = 0 // Hide cursor
	PointerDefault byte = 1 // Restore default OS cursor
	PointerShape   byte = 2 // New cursor shape (Data contains RGBA)
	PointerCached  byte = 3 // Use cached cursor by CacheIndex
)

// PointerUpdate represents a cursor shape change from the server.
type PointerUpdate struct {
	Type       byte   // PointerNull, PointerDefault, PointerShape, or PointerCached
	CacheIndex uint16 // Cache slot index
	HotSpotX   uint16 // Hotspot X offset
	HotSpotY   uint16 // Hotspot Y offset
	Width      uint16 // Cursor width
	Height     uint16 // Cursor height
	Data       []byte // Top-down RGBA pixel data (only for PointerShape)
}

// handlePointerNull notifies the callback to hide the cursor.
func (c *Client) handlePointerNull() {
	c.notifyPointer(&PointerUpdate{Type: PointerNull})
}

// handlePointerDefault notifies the callback to restore the default OS cursor.
func (c *Client) handlePointerDefault() {
	c.notifyPointer(&PointerUpdate{Type: PointerDefault})
}

// pointerListener is an OnPointer callback with the lock that holds its
// live updates back until the pointer it was set with has reached it.
type pointerListener struct {
	fn func(*PointerUpdate)
	mu sync.Mutex
}

// notifyPointer makes u the current pointer and gives it to the OnPointer
// callback, after the pointer that callback was set with.
func (c *Client) notifyPointer(u *PointerUpdate) {
	c.cbMu.Lock()
	c.pointer = u
	l := c.onPointer
	c.cbMu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fn(u)
}

// resetPointer gives a new connection the default pointer, which it has
// until its server shows another, unless that is the current one already.
// Only the goroutine that reconnects delivers pointers at that point.
func (c *Client) resetPointer() {
	c.cbMu.RLock()
	current := c.pointer
	c.cbMu.RUnlock()
	if current != nil && current.Type != PointerDefault {
		c.notifyPointer(&PointerUpdate{Type: PointerDefault})
	}
}

// handlePointerColor decodes a 24bpp color pointer update, caches it
// and notifies.
func (c *Client) handlePointerColor(data []byte) {
	pu, buf, err := pointer.DecodeColorPointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer color decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerNew decodes a variable-bpp pointer update, caches it and
// notifies.
func (c *Client) handlePointerNew(data []byte) {
	pu, buf, err := pointer.DecodeNewPointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer new decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerLarge decodes a large pointer update with 32-bit lengths,
// caches it and notifies.
func (c *Client) handlePointerLarge(data []byte) {
	pu, buf, err := pointer.DecodeLargePointer(c.logPtr, c.pointerBuf, data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer large decode failed", slog.Any("err", err))
		return
	}
	c.pointerBuf = buf
	c.cacheAndNotifyPointer(&pu)
}

// handlePointerCached looks up a cached pointer by index and notifies.
func (c *Client) handlePointerCached(data []byte) {
	idx, err := pointer.DecodeCached(data)
	if err != nil {
		c.logPtr.LogAttrs(context.Background(), slog.LevelError, "pointer cached decode failed", slog.Any("err", err))
		return
	}
	if int(idx) < len(c.pointerCache) && c.pointerCache[idx] != nil {
		c.notifyPointer(c.pointerCache[idx])
	} else {
		c.notifyPointer(&PointerUpdate{Type: PointerCached, CacheIndex: idx})
	}
}

// cacheAndNotifyPointer stores an owned copy of the pointer RGBA data in the
// cache (since pointerBuf is reused) and notifies the callback. It drops a
// shape whose cache index is past the cache the client advertised, so
// that no viewer caches more pointers than that.
func (c *Client) cacheAndNotifyPointer(pu *pointer.Update) {
	if int(pu.CacheIndex) >= len(c.pointerCache) {
		c.logPtr.LogAttrs(context.Background(), slog.LevelWarn, "pointer cache index past the advertised cache",
			slog.Int("cacheIndex", int(pu.CacheIndex)), slog.Int("cacheSize", len(c.pointerCache)))
		return
	}
	update := &PointerUpdate{
		Type:       PointerShape,
		CacheIndex: pu.CacheIndex,
		HotSpotX:   pu.HotSpotX,
		HotSpotY:   pu.HotSpotY,
		Width:      pu.Width,
		Height:     pu.Height,
		Data:       make([]byte, len(pu.Data)),
	}
	copy(update.Data, pu.Data)
	c.pointerCache[pu.CacheIndex] = update
	c.notifyPointer(update)
}

// handleSlowPathPointer dispatches slow-path pointer PDUs (PDUType2Pointer).
// Wire: messageType(u16) + pad(u16) + pointer data.
func (c *Client) handleSlowPathPointer(data []byte) {
	if len(data) < 4 {
		return
	}
	msgType := binary.LittleEndian.Uint16(data[0:2])
	payload := data[4:]

	switch msgType {
	case pointer.MsgPtrSystem:
		sysType, err := pointer.DecodeSystem(payload)
		if err != nil {
			return
		}
		switch sysType {
		case pointer.SystemPtrNull:
			c.handlePointerNull()
		default:
			c.handlePointerDefault()
		}
	case pointer.MsgPtrColor:
		c.handlePointerColor(payload)
	case pointer.MsgPtrNew:
		c.handlePointerNew(payload)
	case pointer.MsgPtrLarge:
		c.handlePointerLarge(payload)
	case pointer.MsgPtrCached:
		c.handlePointerCached(payload)
	case pointer.MsgPtrPosition:
		// Server-side position update — we don't track this
	}
}
