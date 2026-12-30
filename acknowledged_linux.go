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
	info, ok := tcpInfo(conn)
	if !ok {
		return 0, false
	}
	return time.Duration(info.Last_ack_recv) * time.Millisecond, true
}

// unacknowledged returns how many segments the client has sent that the
// other computer has not acknowledged yet, and how long ago it last
// acknowledged any. It reports false where sinceAcknowledged does.
func unacknowledged(conn net.Conn) (segments uint32, ackAge time.Duration, ok bool) {
	info, ok := tcpInfo(conn)
	if !ok {
		return 0, 0, false
	}
	return info.Unacked, time.Duration(info.Last_ack_recv) * time.Millisecond, true
}

// tcpInfo returns the kernel's figures for the TCP connection under conn.
// It reports false for a connection that is not TCP or already closed.
func tcpInfo(conn net.Conn) (*unix.TCPInfo, bool) {
	for {
		wrapped, ok := conn.(interface{ NetConn() net.Conn }) // such as TLS
		if !ok {
			break
		}
		conn = wrapped.NetConn()
	}
	socket, ok := conn.(syscall.Conn)
	if !ok {
		return nil, false
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return nil, false
	}
	var info *unix.TCPInfo
	var infoErr error
	err = raw.Control(func(fd uintptr) {
		info, infoErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	})
	if err != nil || infoErr != nil {
		return nil, false
	}
	return info, true
}
