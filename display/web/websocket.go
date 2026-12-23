package web

import (
	"bufio"
	"crypto/sha1" //nolint:gosec // G505: RFC 6455 derives Sec-WebSocket-Accept with SHA-1
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// wsMagicGUID is the fixed suffix for the WebSocket accept key.
const wsMagicGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// maxWSPayload bounds an incoming message and its converted audio.
const maxWSPayload = 64 * 1024 * 1024

// wsConn wraps a hijacked [net.Conn] with the [bufio.Reader] from the HTTP
// server. Reads go through the buffered reader (so any bytes the HTTP
// server read ahead aren't lost), writes go directly to the connection.
// The write mutex serializes WS frame writes from concurrent goroutines
// (e.g. bitmap send loop + audio send loop).
type wsConn struct {
	net.Conn
	br        *bufio.Reader
	wmu       sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

// Read consumes bytes buffered by the HTTP server before reading the socket.
func (c *wsConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
}

// Write serializes complete frames and keeps the disconnect frame last.
func (c *wsConn) Write(data []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.done:
		return 0, net.ErrClosed
	default:
		return c.Conn.Write(data)
	}
}

// shutdown stops the sender loops and closes the socket to wake readers.
// To send last, if not nil, as the final message, it bounds any in-flight
// write before waiting for the write lock. Every call returns once the
// first one is done, whose message counts.
func (c *wsConn) shutdown(log *slog.Logger, last []byte) {
	c.closeOnce.Do(func() {
		close(c.done)
		if last != nil {
			if err := c.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				log.Warn("disconnect deadline failed", "error", err)
			} else {
				c.wmu.Lock()
				err := writeWSFrame(c.Conn, last)
				c.wmu.Unlock()
				if err != nil {
					log.Warn("disconnect write failed", "error", err)
				}
			}
		}
		if err := c.Close(); err != nil {
			log.Warn("WebSocket close failed", "error", err)
		}
	})
}

// upgradeWebSocket performs the HTTP WebSocket upgrade handshake.
// Returns a *wsConn that wraps the hijacked connection with the
// buffered reader from the HTTP server.
func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !sameOrigin(r) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return nil, errors.New("forbidden origin")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}

	// Compute accept key: SHA1(key + magic GUID) → base64
	h := sha1.New() //nolint:gosec // G401: RFC 6455 derives Sec-WebSocket-Accept with SHA-1
	h.Write([]byte(key))
	h.Write([]byte(wsMagicGUID))
	acceptKey := base64.StdEncoding.EncodeToString(h.Sum(nil))

	// Hijack the connection first
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket: hijack not supported", http.StatusInternalServerError)
		return nil, errors.New("hijack not supported")
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack: %w", err)
	}

	if err := writeUpgradeResponse(conn, bufrw.Writer, acceptKey); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &wsConn{Conn: conn, br: bufrw.Reader, done: make(chan struct{})}, nil
}

// writeUpgradeResponse clears the HTTP deadline and flushes pending bytes
// before writing the upgrade response directly to the connection.
func writeUpgradeResponse(conn net.Conn, buffered *bufio.Writer, acceptKey string) error {
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("clear HTTP deadline: %w", err)
	}
	if err := buffered.Flush(); err != nil {
		return fmt.Errorf("flush stale: %w", err)
	}

	// Write upgrade response directly to the raw TCP connection,
	// bypassing bufio.Writer entirely.
	response := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acceptKey + "\r\n\r\n"
	if _, err := conn.Write([]byte(response)); err != nil {
		return fmt.Errorf("write upgrade: %w", err)
	}
	return nil
}

// binaryFrame fills the ten bytes reserved before a payload and returns
// only the header and payload bytes that should go on the wire. Prepare
// the frame once before sharing it with multiple writers.
func binaryFrame(buf []byte) []byte {
	n := len(buf[10:])
	switch {
	case n < 126:
		buf[8] = 0x82 // FIN + binary
		buf[9] = byte(n)
		return buf[8:]
	case n < 65536:
		buf[6] = 0x82
		buf[7] = 126
		binary.BigEndian.PutUint16(buf[8:10], uint16(n))
		return buf[6:]
	default:
		buf[0] = 0x82
		buf[1] = 127
		binary.BigEndian.PutUint64(buf[2:10], uint64(n))
		return buf
	}
}

// writeWSFrame adds a header to a copy of the payload.
func writeWSFrame(w io.Writer, payload []byte) error {
	buf := make([]byte, 10+len(payload))
	copy(buf[10:], payload)
	_, err := w.Write(binaryFrame(buf))
	return err
}

// readWSPayload reads and unmasks the payload using the second header byte.
// It reuses buf when the payload fits.
func readWSPayload(r io.Reader, length byte, buf []byte) ([]byte, error) {
	payloadLen := uint64(length & 0x7F)
	switch payloadLen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return nil, err
		}
		payloadLen = binary.BigEndian.Uint64(ext[:])
	}

	var mask [4]byte
	masked := length&0x80 != 0
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return nil, err
		}
	}

	if payloadLen > maxWSPayload {
		return nil, fmt.Errorf("WebSocket payload too large: %d bytes", payloadLen)
	}
	n := int(payloadLen)
	if len(buf) < n {
		buf = make([]byte, n)
	}
	payload := buf[:n]
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return payload, nil
}

// readWSFrame handles pings and returns the next data frame. It returns
// [io.EOF] on a close frame or connection close.
func readWSFrame(rw io.ReadWriter, buf []byte, log *slog.Logger) ([]byte, error) {
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(rw, hdr[:]); err != nil {
			return nil, err
		}
		opcode := hdr[0] & 0x0F
		payload, err := readWSPayload(rw, hdr[1], buf)
		if err != nil {
			return nil, err
		}

		switch opcode {
		case 0x08: // Close
			log.Debug("received close frame", "payloadBytes", len(payload))
			return nil, io.EOF
		case 0x09: // Ping → respond with pong
			if _, err := rw.Write([]byte{0x8A, 0}); err != nil {
				return nil, fmt.Errorf("write pong: %w", err)
			}
			continue
		case 0x0A: // Pong — ignore
			continue
		default:
			return payload, nil
		}
	}
}
