package rdp

import (
	"fmt"
	"io"
	"net"
	"time"
)

// sessionWriteLimit bounds a single packet, including a keepalive.
// Each chunk of a large channel message gets its own deadline.
const sessionWriteLimit = 30 * time.Second

// sessionConn bounds writes on the negotiated stream. The client's
// writeMu serializes all packet writes, including the check for failure.
type sessionConn struct {
	net.Conn
	client *Client
	done   <-chan struct{}
	failed error
}

// Write sends one packet under the client's writeMu. Never continue on
// a stream that may have delivered only a prefix of a packet.
func (s *sessionConn) Write(p []byte) (int, error) {
	if s.failed != nil {
		return 0, s.failed
	}
	if err := s.SetWriteDeadline(time.Now().Add(sessionWriteLimit)); err != nil {
		return 0, s.abort(fmt.Errorf("setting write deadline: %w", err))
	}
	n, err := s.Conn.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, s.abort(fmt.Errorf("writing session packet: %w", err))
	}
	if err := s.SetWriteDeadline(time.Time{}); err != nil {
		return n, s.abort(fmt.Errorf("clearing write deadline: %w", err))
	}
	return n, nil
}

// abort stops further writes immediately. Cleanup can join this very
// writer, so run it separately and bind it to this connection.
func (s *sessionConn) abort(err error) error {
	s.failed = err
	go s.client.disconnect(err, s.done)
	return err
}
