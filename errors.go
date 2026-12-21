package rdp

import (
	"errors"
	"fmt"
)

// Client errors
var (
	ErrNoHost                 = errors.New("host is required")
	ErrConnectionFailed       = errors.New("connection failed")
	ErrNegotiationFailed      = errors.New("protocol negotiation failed")
	ErrTLSFailed              = errors.New("TLS handshake failed")
	ErrAuthFailed             = errors.New("authentication failed")
	ErrMCSConnectFailed       = errors.New("MCS connect failed")
	ErrMCSChannelJoinFailed   = errors.New("MCS channel join failed")
	ErrSecurityExchangeFailed = errors.New("security exchange failed")
	ErrLicensingFailed        = errors.New("licensing failed")
	ErrCapabilitiesFailed     = errors.New("capabilities exchange failed")
	ErrFinalizationFailed     = errors.New("connection finalization failed")
	ErrDisconnected           = errors.New("disconnected by server")
	ErrAlreadyConnected       = errors.New("client is already connecting or connected")
	ErrNotConnected           = errors.New("not connected")
	ErrNotSupported           = errors.New("not supported by the server")
	ErrReconnectFailed        = errors.New("reconnect failed")
	ErrHeartbeatTimeout       = errors.New("heartbeat timeout")
	ErrMonitorPrimaryCount    = errors.New("exactly one primary monitor required")
	ErrMonitorPrimaryPosition = errors.New("primary monitor must be at position (0,0)")
	ErrDriveNameRequired      = errors.New("drive name is required")
	ErrServerRedirect         = errors.New("server redirection")
)

// errCertificateRejected distinguishes the application's verdict from
// an interrupted TLS handshake. The original verifier error is wrapped too.
var errCertificateRejected = errors.New("server certificate rejected")

// errBitmapFormat reports an uncompressed bitmap whose depth or length
// does not describe complete rows.
var errBitmapFormat = errors.New("unsupported bitmap layout")

// errMonitorLayout reports a multi-monitor layout that does not span a
// desktop the protocol can describe.
var errMonitorLayout = errors.New("invalid monitor layout")

// MCSDisconnectError carries the reason code sent by the server in an
// MCS Disconnect Provider Ultimatum.
type MCSDisconnectError struct {
	Reason int
}

// Error includes the raw reason even for unknown codes.
func (e *MCSDisconnectError) Error() string {
	return fmt.Sprintf("%s: MCS Disconnect Provider Ultimatum (reason=%d)", ErrDisconnected, e.Reason)
}

// Unwrap identifies the message as a server disconnect.
func (e *MCSDisconnectError) Unwrap() error { return ErrDisconnected }
