package web

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// dialWebSocket performs a manual WebSocket handshake to the given URL path
// on a test server, returning the raw connection for frame-level testing.
func dialWebSocket(t *testing.T, serverURL, path string) net.Conn {
	t.Helper()

	addr := strings.TrimPrefix(serverURL, "http://")
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// Send upgrade request
	key := "dGhlIHNhbXBsZSBub25jZQ==" // fixed test key
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, addr, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		t.Fatalf("write upgrade: %v", err)
	}

	// Read response
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		t.Fatalf("expected 101, got %d", resp.StatusCode)
	}

	// Verify accept key
	h := sha1.New()
	h.Write([]byte(key))
	h.Write([]byte(wsMagicGUID))
	wantAccept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	gotAccept := resp.Header.Get("Sec-WebSocket-Accept")
	if gotAccept != wantAccept {
		conn.Close()
		t.Fatalf("Sec-WebSocket-Accept = %q, want %q", gotAccept, wantAccept)
	}

	return bufferedConn{conn, br}
}

// bufferedConn reads through the reader that parsed the upgrade
// response, which can already hold the first frames the server sent.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

// Read reads the buffered bytes first, then the connection.
func (c bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// First bytes of a final client frame: text and binary.
const (
	wsText   byte = 0x81
	wsBinary byte = 0x82
)

// sendClientFrame sends a masked WebSocket frame (as browsers do) whose
// first byte is first, such as wsBinary.
func sendClientFrame(conn net.Conn, first byte, payload []byte) error {
	n := len(payload)
	var hdr [14]byte // max: 10 header + 4 mask
	hdr[0] = first

	var hdrLen int
	switch {
	case n < 126:
		hdr[1] = 0x80 | byte(n) // masked + length
		hdrLen = 2
	case n < 65536:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	// Mask key (fixed for testing)
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	copy(hdr[hdrLen:], mask[:])
	hdrLen += 4

	// Mask payload
	masked := make([]byte, n)
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}

	if _, err := conn.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	_, err := conn.Write(masked)
	return err
}

// recordingConn records writes and can fail each operation independently.
type recordingConn struct {
	net.Conn
	errDeadline error
	errWrite    error
	errClose    error
	deadlines   int
	writes      [][]byte
	closes      int
}

// SetDeadline injects a failure before any bytes are written.
func (c *recordingConn) SetDeadline(time.Time) error { return c.errDeadline }

// SetWriteDeadline counts attempts to bound a disconnect notification.
func (c *recordingConn) SetWriteDeadline(time.Time) error {
	c.deadlines++
	return c.errDeadline
}

// Write records exactly which message reached the connection.
func (c *recordingConn) Write(data []byte) (int, error) {
	c.writes = append(c.writes, bytes.Clone(data))
	if c.errWrite != nil {
		return 0, c.errWrite
	}
	return len(data), nil
}

// Close counts cleanup attempts even if closing fails.
func (c *recordingConn) Close() error {
	c.closes++
	return c.errClose
}

// upgradeWriter supplies the test connection and the HTTP buffers.
type upgradeWriter struct {
	*httptest.ResponseRecorder
	conn *recordingConn
	rw   *bufio.ReadWriter
}

// Hijack hands the connection to the upgrade code.
func (w *upgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.rw, nil
}

// TestUpgradeFailures checks the failed operation and connection cleanup.
func TestUpgradeFailures(t *testing.T) {
	tests := []struct {
		name        string
		errDeadline error
		buffered    string
		wantWrite   string
		errWant     error
	}{
		{"deadline", net.ErrClosed, "", "", net.ErrClosed},
		{"flush", nil, "pending", "pending", io.ErrShortWrite},
		{"response", nil, "", "HTTP/1.1 101 ", io.ErrShortWrite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &recordingConn{errDeadline: tt.errDeadline, errWrite: io.ErrShortWrite, errClose: io.ErrClosedPipe}
			rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
			if _, err := rw.WriteString(tt.buffered); err != nil {
				t.Fatal(err)
			}
			w := &upgradeWriter{httptest.NewRecorder(), conn, rw}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			got, err := upgradeWebSocket(w, req)
			if got != nil || !errors.Is(err, tt.errWant) {
				t.Fatalf("upgrade = %v, %v, want failure at %s", got, err, tt.name)
			}
			if conn.closes != 1 || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("close calls = %d, want one close with error preserved, got %v", conn.closes, err)
			}
			if tt.wantWrite == "" {
				if len(conn.writes) != 0 {
					t.Fatalf("unexpected writes after deadline failure: %q", conn.writes)
				}
			} else if len(conn.writes) != 1 || !bytes.HasPrefix(conn.writes[0], []byte(tt.wantWrite)) {
				t.Fatalf("writes = %q, want one starting with %q", conn.writes, tt.wantWrite)
			}
		})
	}
}

// TestPongWriteFailure checks that a failed reply stops the read loop.
func TestPongWriteFailure(t *testing.T) {
	// A masked empty ping followed by a separate binary frame.
	input := bytes.NewReader([]byte{0x89, 0x80, 1, 2, 3, 4, 0x82, 1, 42})
	conn := &recordingConn{errWrite: io.ErrShortWrite}
	rw := struct {
		io.Reader
		io.Writer
	}{input, conn}
	data, err := readWSFrame(rw, nil, slog.New(slog.DiscardHandler))
	if len(conn.writes) != 1 || !bytes.Equal(conn.writes[0], []byte{0x8a, 0}) {
		t.Fatalf("writes = %x, want one pong", conn.writes)
	}
	if !errors.Is(err, io.ErrShortWrite) || data != nil || input.Len() != 3 {
		t.Fatalf("got data %x, error %v and %d unread bytes, want pong failure before next frame", data, err, input.Len())
	}
}

// TestBinaryFrameLengths checks the boundaries of all three header sizes.
func TestBinaryFrameLengths(t *testing.T) {
	tests := []struct {
		size   int
		header []byte
	}{
		{125, []byte{0x82, 125}},
		{126, []byte{0x82, 126, 0, 126}},
		{65535, []byte{0x82, 126, 0xff, 0xff}},
		{65536, []byte{0x82, 127, 0, 0, 0, 0, 0, 1, 0, 0}},
	}
	for _, tt := range tests {
		payload := bytes.Repeat([]byte{0xa5}, tt.size)
		var got bytes.Buffer
		if err := writeWSFrame(&got, payload); err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(got.Bytes(), tt.header) || !bytes.Equal(got.Bytes()[len(tt.header):], payload) {
			t.Errorf("size %d: unexpected header or payload, first ten bytes %x", tt.size, got.Bytes()[:min(10, got.Len())])
		}
	}
}

// TestWebSocketUpgrade checks a masked binary frame and its echo.
func TestWebSocketUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		// Read one frame and echo it back
		buf := make([]byte, 1024)
		payload, err := readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Errorf("readWSFrame: %v", err)
			return
		}
		if err := writeWSFrame(conn, payload); err != nil {
			t.Errorf("writeWSFrame: %v", err)
		}
	}))
	defer server.Close()

	conn := dialWebSocket(t, server.URL, "/")
	defer conn.Close()

	// Send "hello" as a masked text frame; the server reads any data frame.
	if err := sendClientFrame(conn, wsText, []byte("hello")); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Read the echoed frame (server sends unmasked)
	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		t.Fatalf("read hdr: %v", err)
	}
	if hdr[0] != 0x82 {
		t.Fatalf("expected opcode 0x82, got 0x%02X", hdr[0])
	}
	pLen := int(hdr[1] & 0x7F)
	if pLen != 5 {
		t.Fatalf("expected payload length 5, got %d", pLen)
	}
	payload := make([]byte, pLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if string(payload) != "hello" {
		t.Fatalf("got %q, want %q", payload, "hello")
	}
}

// TestWebSocketLargeFrame checks the extended 16-bit payload length.
func TestWebSocketLargeFrame(t *testing.T) {
	// Test with a payload > 125 bytes (triggers 16-bit length encoding)
	testData := make([]byte, 300)
	for i := range testData {
		testData[i] = byte(i)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		payload, err := readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Errorf("readWSFrame: %v", err)
			return
		}
		writeWSFrame(conn, payload)
	}))
	defer server.Close()

	conn := dialWebSocket(t, server.URL, "/")
	defer conn.Close()

	if err := sendClientFrame(conn, wsBinary, testData); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Read response header
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		t.Fatalf("read hdr: %v", err)
	}
	if hdr[0] != 0x82 {
		t.Fatalf("expected opcode 0x82, got 0x%02X", hdr[0])
	}
	if hdr[1] != 126 {
		t.Fatalf("expected 16-bit length marker (126), got %d", hdr[1])
	}
	pLen := int(binary.BigEndian.Uint16(hdr[2:4]))
	if pLen != 300 {
		t.Fatalf("expected payload length 300, got %d", pLen)
	}
	payload := make([]byte, pLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	for i, b := range payload {
		if b != byte(i) {
			t.Fatalf("mismatch at byte %d: got %d, want %d", i, b, byte(i))
		}
	}
}

// TestWebSocketWithServeMux checks upgrades on the dedicated viewer route.
func TestWebSocketWithServeMux(t *testing.T) {
	// Mimics the real setup: ServeMux with "/" and "/ws" handlers
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("hello"))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		payload, err := readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Errorf("readWSFrame: %v", err)
			return
		}
		writeWSFrame(conn, payload)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	conn := dialWebSocket(t, server.URL, "/ws")
	defer conn.Close()

	// Send "test" as a masked binary frame
	if err := sendClientFrame(conn, wsBinary, []byte("test")); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Read the echoed frame
	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		t.Fatalf("read hdr: %v", err)
	}
	if hdr[0] != 0x82 {
		t.Fatalf("expected opcode 0x82, got 0x%02X", hdr[0])
	}
	pLen := int(hdr[1] & 0x7F)
	payload := make([]byte, pLen)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if string(payload) != "test" {
		t.Fatalf("got %q, want %q", payload, "test")
	}
}

// TestWebSocketHTTPKeepAlive tests WebSocket upgrade on a connection that
// previously served a regular HTTP request (HTTP keep-alive reuse).
func TestWebSocketHTTPKeepAlive(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("page"))
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		payload, err := readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Errorf("readWSFrame: %v", err)
			return
		}
		writeWSFrame(conn, payload)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	// Open a single TCP connection and do TWO requests:
	// 1. GET / (regular HTTP)
	// 2. GET /ws (WebSocket upgrade) on the SAME connection
	addr := strings.TrimPrefix(server.URL, "http://")
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Request 1: regular HTTP GET /
	httpReq := fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive\r\n\r\n", addr)
	if _, err := conn.Write([]byte(httpReq)); err != nil {
		t.Fatalf("write HTTP req: %v", err)
	}

	// Read HTTP response (consume it fully)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read HTTP resp: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "page" {
		t.Fatalf("HTTP body = %q, want %q", body, "page")
	}

	// Request 2: WebSocket upgrade on the SAME connection
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	wsReq := fmt.Sprintf("GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		addr, key)
	if _, err := conn.Write([]byte(wsReq)); err != nil {
		t.Fatalf("write WS req: %v", err)
	}

	// Read 101 response
	resp2, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read WS resp: %v", err)
	}
	if resp2.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", resp2.StatusCode)
	}

	// Send a WebSocket frame (must use br for reads since it may have buffered data)
	if err := sendClientFrame(conn, wsBinary, []byte("keepalive")); err != nil {
		t.Fatalf("send: %v", err)
	}

	// Read echoed frame through the buffered reader
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read hdr: %v (buffered=%d)", err, br.Buffered())
	}
	if hdr[0] != 0x82 {
		t.Fatalf("expected opcode 0x82, got 0x%02X", hdr[0])
	}
	pLen := int(hdr[1] & 0x7F)
	payload := make([]byte, pLen)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if string(payload) != "keepalive" {
		t.Fatalf("got %q, want %q", payload, "keepalive")
	}
}

// TestWebSocketCloseFrame checks that a close frame ends the read loop.
func TestWebSocketCloseFrame(t *testing.T) {
	closeSeen := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		buf := make([]byte, 1024)
		_, err = readWSFrame(conn, buf, slog.New(slog.DiscardHandler))
		if errors.Is(err, io.EOF) {
			close(closeSeen)
			return
		}
		if err != nil {
			t.Errorf("readWSFrame: unexpected error: %v", err)
		}
	}))
	defer server.Close()

	conn := dialWebSocket(t, server.URL, "/")
	defer conn.Close()

	// Send a masked close frame: opcode=0x08, status code 1000
	var frame [8]byte
	frame[0] = 0x88 // FIN + close
	frame[1] = 0x82 // masked, 2 bytes payload
	mask := [4]byte{0xAA, 0xBB, 0xCC, 0xDD}
	copy(frame[2:6], mask[:])
	// Close code 1000 (normal closure) = 0x03E8, masked
	frame[6] = 0x03 ^ mask[0]
	frame[7] = 0xE8 ^ mask[1]

	if _, err := conn.Write(frame[:]); err != nil {
		t.Fatalf("send close: %v", err)
	}

	<-closeSeen
}
