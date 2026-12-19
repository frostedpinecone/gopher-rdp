// Package util holds helpers shared by the protocol packages: log/slog
// attributes that show numbers and bytes in hex, and PPM image output.
//
// The hex attributes format lazily: [fmt.Sprintf] only runs when a
// handler writes the record, so a disabled log level costs no
// formatting.
package util

import (
	"encoding/hex"
	"fmt"
	"log/slog"
)

// Hex2 returns a [slog.Attr] that lazily formats val as "0x%02X".
func Hex2(key string, val uint8) slog.Attr { return slog.Any(key, h2(val)) }

// Hex4 returns a [slog.Attr] that lazily formats val as "0x%04X".
func Hex4(key string, val uint16) slog.Attr { return slog.Any(key, h4(val)) }

// Hex8 returns a [slog.Attr] that lazily formats val as "0x%08X".
func Hex8(key string, val uint32) slog.Attr { return slog.Any(key, h8(val)) }

// Bytes returns a [slog.Attr] that lazily formats val as lowercase hex
// bytes without separators.
func Bytes(key string, val []byte) slog.Attr { return slog.Any(key, hBytes(val)) }

// h2 is a byte shown as two hex digits.
type h2 uint8

// h4 is a 16-bit value shown as four hex digits.
type h4 uint16

// h8 is a 32-bit value shown as eight hex digits.
type h8 uint32

// hBytes is a byte slice shown as hex.
type hBytes []byte

// LogValue formats h when a handler writes the record.
func (h h2) LogValue() slog.Value { return slog.StringValue(fmt.Sprintf("0x%02X", uint8(h))) }

// LogValue formats h when a handler writes the record.
func (h h4) LogValue() slog.Value { return slog.StringValue(fmt.Sprintf("0x%04X", uint16(h))) }

// LogValue formats h when a handler writes the record.
func (h h8) LogValue() slog.Value { return slog.StringValue(fmt.Sprintf("0x%08X", uint32(h))) }

// LogValue formats h when a handler writes the record.
func (h hBytes) LogValue() slog.Value { return slog.StringValue(hex.EncodeToString(h)) }
