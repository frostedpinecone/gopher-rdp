package rdp

import (
	"net"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// sinceAcknowledged returns how long ago the other computer last answered
// at the TCP level, which it does for everything the client sends, whether
// or not the server has anything to say. It reports false for a connection
// that is not TCP or already closed.
func sinceAcknowledged(conn net.Conn) (time.Duration, bool) {
	for {
		wrapped, ok := conn.(interface{ NetConn() net.Conn }) // such as TLS
		if !ok {
			break
		}
		conn = wrapped.NetConn()
	}
	socket, ok := conn.(syscall.Conn)
	if !ok {
		return 0, false
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return 0, false
	}
	var info *unix.TCPInfo
	var infoErr error
	err = raw.Control(func(fd uintptr) {
		info, infoErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	})
	if err != nil || infoErr != nil {
		return 0, false
	}
	return time.Duration(info.Last_ack_recv) * time.Millisecond, true
}
