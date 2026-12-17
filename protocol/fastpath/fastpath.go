// Package fastpath decodes Fast-Path Output Update PDUs (MS-RDPBCGR 2.2.9.1.2).
//
// Fast-path packets bypass TPKT/X.224/MCS/ShareControl/ShareData and use a
// compact framing: 1-byte header + 1-2 byte length, followed by an array of
// TS_FP_UPDATE entries.
package fastpath

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
)

// Update type codes (bits 0-3 of updateHeader).
const (
	UpdateOrders      = 0x0
	UpdateBitmap      = 0x1
	UpdatePalette     = 0x2
	UpdateSynchronize = 0x3
	UpdateSurfCmds    = 0x4
	UpdatePtrNull     = 0x5
	UpdatePtrDefault  = 0x6
	UpdatePtrPosition = 0x8
	UpdatePtrColor    = 0x9
	UpdatePtrCached   = 0xA
	UpdatePtrNew      = 0xB
	UpdatePtrLarge    = 0xC
)

// Fragmentation flags (bits 4-5 of updateHeader).
const (
	FragSingle = 0x0
	FragLast   = 0x1
	FragFirst  = 0x2
	FragNext   = 0x3
)

// Update is a single entry from the fpOutputUpdates array in a fast-path PDU.
type Update struct {
	Code             byte   // bits 0-3 of updateHeader
	Frag             byte   // bits 4-5 of updateHeader
	CompressionFlags byte   // compressionFlags byte (0 when not compressed)
	Data             []byte // sub-slice of input buffer (no copy)
}

// errShortUpdate reports an incomplete update header or payload.
var errShortUpdate = errors.New("fast-path update data too short")

// DecodeUpdates extracts updates from a fast-path packet body. Payloads
// share the input buffer. A truncated entry invalidates the whole packet.
func DecodeUpdates(log *slog.Logger, data []byte) ([]Update, error) {
	updates := make([]Update, 0, 8)
	for len(data) > 0 {
		header := data[0]
		data = data[1:]
		update := Update{Code: header & 0x0f, Frag: (header >> 4) & 3}

		// FASTPATH_OUTPUT_COMPRESSION_USED adds one flags byte.
		if header&0x80 != 0 {
			if len(data) < 1 {
				return nil, errShortUpdate
			}
			update.CompressionFlags = data[0]
			data = data[1:]
		}
		if len(data) < 2 {
			return nil, errShortUpdate
		}
		size := int(binary.LittleEndian.Uint16(data))
		data = data[2:]
		if size > len(data) {
			return nil, errShortUpdate
		}
		update.Data = data[:size:size]
		updates = append(updates, update)
		data = data[size:]
	}

	log.LogAttrs(context.Background(), slog.LevelDebug, "fast-path updates decoded", slog.Int("count", len(updates)))
	return updates, nil
}
