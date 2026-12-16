package web

import (
	"bufio"
	"crypto/sha1"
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

// wsConn wraps a hijacked [net.Conn] with the [bufio.Reader] from the HTTP
// server. Reads go through the buffered reader (so any bytes the HTTP
// server read ahead aren't lost), writes go directly to the connection.
// The write mutex serializes WS frame writes from concurrent goroutines
// (e.g. bitmap send loop + audio send loop).
type wsConn struct {
	net.Conn
	br  *bufio.Reader
	wmu sync.Mutex
}

// Read consumes bytes buffered by the HTTP server before reading the socket.
func (c *wsConn) Read(p []byte) (int, error) {
	return c.br.Read(p)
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
	h := sha1.New()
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
	return &wsConn{Conn: conn, br: bufrw.Reader}, nil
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

// writeWSFrameDirect writes a WebSocket binary frame using a caller-provided
// buffer that has 10 bytes of header room before the payload. The buffer
// layout is: [10 bytes reserved][payload...]. The function writes the WS
// header into the reserved space and writes exactly hdr+payload in one call.
// This avoids allocating a frame buffer on every write.
func writeWSFrameDirect(w io.Writer, buf []byte, payloadLen int) error {
	// buf[0:10] is header room, buf[10:10+payloadLen] is payload.
	n := payloadLen
	var hdrLen int
	switch {
	case n < 126:
		hdrLen = 2
	case n < 65536:
		hdrLen = 4
	default:
		hdrLen = 10
	}

	// Write header into the reserved space just before the payload.
	hdrStart := 10 - hdrLen
	buf[hdrStart] = 0x82 // FIN + binary opcode
	switch hdrLen {
	case 2:
		buf[hdrStart+1] = byte(n)
	case 4:
		buf[hdrStart+1] = 126
		binary.BigEndian.PutUint16(buf[hdrStart+2:hdrStart+4], uint16(n))
	case 10:
		buf[hdrStart+1] = 127
		binary.BigEndian.PutUint64(buf[hdrStart+2:hdrStart+10], uint64(n))
	}

	_, err := w.Write(buf[hdrStart : 10+n])
	return err
}

// writeWSFrame writes a WebSocket binary frame. It allocates a temporary
// buffer — use writeWSFrameDirect for the zero-alloc hot path.
func writeWSFrame(w io.Writer, payload []byte) error {
	buf := make([]byte, 10+len(payload))
	copy(buf[10:], payload)
	return writeWSFrameDirect(w, buf, len(payload))
}

// lockedWriteWSFrameDirect is like writeWSFrameDirect but holds the wsConn
// write mutex, making it safe for concurrent use from multiple goroutines.
func lockedWriteWSFrameDirect(c *wsConn, buf []byte, payloadLen int) error {
	c.wmu.Lock()
	err := writeWSFrameDirect(c, buf, payloadLen)
	c.wmu.Unlock()
	return err
}

// lockedWriteWSFrame is like writeWSFrame but holds the wsConn write mutex.
func lockedWriteWSFrame(c *wsConn, payload []byte) error {
	c.wmu.Lock()
	err := writeWSFrame(c, payload)
	c.wmu.Unlock()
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

	const maxWSPayload = 64 * 1024 * 1024 // 64 MB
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
