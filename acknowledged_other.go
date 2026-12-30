//go:build !linux

package rdp

import (
	"net"
	"time"
)

// sinceAcknowledged reports false: on this system the client does not ask
// whether the other computer still answers at the TCP level.
func sinceAcknowledged(net.Conn) (time.Duration, bool) { return 0, false }

// unacknowledged reports false: on this system the client does not ask
// how much of what it sent still waits for an acknowledgement.
func unacknowledged(net.Conn) (segments uint32, ackAge time.Duration, ok bool) {
	return 0, 0, false
}
