//go:build !linux

package rdp

import (
	"net"
	"time"
)

// sinceAcknowledged reports false: on this system the client does not ask
// whether the other computer still answers at the TCP level.
func sinceAcknowledged(net.Conn) (time.Duration, bool) { return 0, false }
