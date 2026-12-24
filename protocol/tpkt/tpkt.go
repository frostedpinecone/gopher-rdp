// Package tpkt implements the TPKT transport protocol (RFC 1006).
// TPKT provides a way to transport ISO 8073 (X.224) packets over TCP.
//
// TPKT Header format:
//
//	+--------+--------+--------+--------+
//	| version| reserved|    length      |
//	+--------+--------+--------+--------+
//	|             TPDU data             |
//	|               ...                 |
//	+-----------------------------------+
//
// version:  8 bits, must be 3
// reserved: 8 bits, must be 0
// length:   16 bits, big-endian, total packet length including header
package tpkt

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/frostedpinecone/gopher-rdp/util"
)

const (
	// Version is the TPKT protocol version (always 3)
	Version = 3

	// HeaderSize is the size of the TPKT header in bytes
	HeaderSize = 4

	// MaxPacketSize is the maximum TPKT packet size (64KB)
	MaxPacketSize = 65535
)

// PacketType distinguishes TPKT (slow-path) from fast-path framing.
type PacketType int

// Framing types recognized by ReadPacket.
const (
	PacketTPKT     PacketType = iota // TPKT-framed slow-path PDU
	PacketFastPath                   // Fast-path output PDU
)

// Conn wraps a TCP connection and provides TPKT framing
type Conn struct {
	conn    net.Conn
	header  [HeaderSize]byte // reusable header buffer for reads
	readBuf []byte           // reusable payload buffer for ReadPacket (grows as needed)
	arrived time.Time        // when the last ReadPacket had the first byte
	size    int              // bytes the last ReadPacket read
	log     *slog.Logger
}

// NewConn creates a new TPKT connection wrapper
func NewConn(conn net.Conn, log *slog.Logger) *Conn {
	return &Conn{conn: conn, log: log}
}

// Read reads a complete TPKT packet, returning the payload (without header)
func (c *Conn) Read() ([]byte, error) {
	// Read TPKT header (4 bytes) into reusable buffer
	if _, err := io.ReadFull(c.conn, c.header[:]); err != nil {
		return nil, fmt.Errorf("failed to read TPKT header: %w", err)
	}

	// Validate version
	if c.header[0] != Version {
		return nil, fmt.Errorf("invalid TPKT version: got %d, expected %d", c.header[0], Version)
	}

	payloadSize, err := c.tpktPayloadSize()
	if err != nil {
		return nil, err
	}
	payload := make([]byte, payloadSize)
	if _, err := io.ReadFull(c.conn, payload); err != nil {
		return nil, fmt.Errorf("failed to read TPKT payload: %w", err)
	}

	c.log.LogAttrs(context.Background(), slog.LevelDebug, "TPKT read", slog.Int("payloadLen", payloadSize))
	return payload, nil
}

// ReadPacket reads either a TPKT or fast-path PDU from the connection.
// It peeks at the first byte: 0x03 means TPKT (returns PacketTPKT with the
// X.224 payload and action=0x03), anything else is fast-path framing (returns
// PacketFastPath with the PDU body after the length field and the action byte,
// which contains security flags in bits 6-7).
//
// The returned slice is backed by an internal buffer and is only valid until
// the next call to ReadPacket.
func (c *Conn) ReadPacket() (PacketType, byte, []byte, error) {
	if _, err := io.ReadFull(c.conn, c.header[:1]); err != nil {
		return 0, 0, nil, fmt.Errorf("failed to read packet header: %w", err)
	}
	c.arrived = time.Now()

	action := c.header[0]
	kind, name := PacketFastPath, "fast-path"
	var size int
	var err error
	if action == Version {
		kind, name = PacketTPKT, "TPKT"
		if _, err = io.ReadFull(c.conn, c.header[1:]); err != nil {
			return 0, 0, nil, fmt.Errorf("failed to read TPKT header: %w", err)
		}
		size, err = c.tpktPayloadSize()
		c.size = HeaderSize
	} else {
		size, err = c.readFastPathSize()
	}
	if err != nil {
		return 0, 0, nil, err
	}

	payload := c.growReadBuf(size)
	if _, err := io.ReadFull(c.conn, payload); err != nil {
		return 0, 0, nil, fmt.Errorf("failed to read %s payload: %w", name, err)
	}
	c.size += size
	c.log.LogAttrs(context.Background(), slog.LevelDebug, "packet read", slog.String("framing", name),
		util.Hex2("action", action), slog.Int("len", size))
	return kind, action, payload, nil
}

// LastPacket returns when the first byte of the packet that ReadPacket
// returned last arrived, and the packet's size with its header.
func (c *Conn) LastPacket() (arrived time.Time, size int) {
	return c.arrived, c.size
}

// tpktPayloadSize excludes the fixed header from the 16-bit wire length.
func (c *Conn) tpktPayloadSize() (int, error) {
	length := int(binary.BigEndian.Uint16(c.header[2:]))
	if length < HeaderSize {
		return 0, fmt.Errorf("invalid TPKT length: %d (minimum is %d)", length, HeaderSize)
	}
	return length - HeaderSize, nil
}

// readFastPathSize reads either length form after the action byte.
func (c *Conn) readFastPathSize() (int, error) {
	if _, err := io.ReadFull(c.conn, c.header[1:2]); err != nil {
		return 0, fmt.Errorf("failed to read fast-path length: %w", err)
	}
	length, header := int(c.header[1]), 2
	if length&0x80 != 0 {
		if _, err := io.ReadFull(c.conn, c.header[2:3]); err != nil {
			return 0, fmt.Errorf("failed to read fast-path length byte 2: %w", err)
		}
		length = (length&0x7f)<<8 | int(c.header[2])
		header++
	}
	c.size = header
	if length < header {
		return 0, fmt.Errorf("invalid fast-path length: %d (consumed %d)", length, header)
	}
	return length - header, nil
}

// growReadBuf returns a slice of length n backed by c.readBuf,
// growing the buffer if necessary. Zero allocations in steady state.
func (c *Conn) growReadBuf(n int) []byte {
	if cap(c.readBuf) < n {
		c.readBuf = make([]byte, n)
	}
	return c.readBuf[:n]
}

// Write writes data as a TPKT packet
func (c *Conn) Write(data []byte) error {
	size := len(data)
	if size > MaxPacketSize-HeaderSize {
		return fmt.Errorf("packet too large: %d payload bytes (max %d)", size, MaxPacketSize-HeaderSize)
	}
	totalLen := HeaderSize + size

	// Build packet: header + data
	packet := make([]byte, totalLen)
	packet[0] = Version
	packet[1] = 0 // reserved
	binary.BigEndian.PutUint16(packet[2:4], uint16(totalLen))
	copy(packet[HeaderSize:], data)

	if err := c.WriteDirect(packet); err != nil {
		return err
	}

	c.log.LogAttrs(context.Background(), slog.LevelDebug, "TPKT write", slog.Int("payloadLen", len(data)))
	return nil
}

// WriteDirect writes a pre-assembled TPKT packet (header already included)
// directly to the TCP connection. No allocation, no copy.
func (c *Conn) WriteDirect(packet []byte) error {
	n, err := c.conn.Write(packet)
	if err != nil {
		return fmt.Errorf("failed to write TPKT packet: %w", err)
	}
	if n != len(packet) {
		return fmt.Errorf("wrote %d of %d TPKT bytes: %w", n, len(packet), io.ErrShortWrite)
	}
	return nil
}

// Close closes the underlying connection
func (c *Conn) Close() error {
	return c.conn.Close()
}

// LocalAddr returns the local network address
func (c *Conn) LocalAddr() net.Addr {
	return c.conn.LocalAddr()
}

// RemoteAddr returns the remote network address
func (c *Conn) RemoteAddr() net.Addr {
	return c.conn.RemoteAddr()
}

// GetTCPConn returns the underlying TCP connection for TLS upgrade
func (c *Conn) GetTCPConn() net.Conn {
	return c.conn
}

// SetTCPConn replaces the underlying connection (used after TLS upgrade)
func (c *Conn) SetTCPConn(conn net.Conn) {
	c.conn = conn
}
