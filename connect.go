package rdp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
	"github.com/frostedpinecone/gopher-rdp/util"
)

// Connect dials the server and blocks through session negotiation, for
// at most a minute. On success the client receives updates in the
// background. An initial failure ends the session and is returned directly.
//
// Call Connect once per client. Further calls during setup, an active
// session or recovery return [ErrAlreadyConnected] without disturbing
// the session. After shutdown Connect returns [net.ErrClosed].
func (c *Client) Connect() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return net.ErrClosed
	}
	if c.connecting || c.reconnecting || c.State() == StateConnected {
		c.closeMu.Unlock()
		return ErrAlreadyConnected
	}
	c.connecting = true
	c.closeMu.Unlock()

	err := c.connect()
	if err != nil {
		// Close may have interrupted setup before it created all the
		// handlers. Only this goroutine can safely release them now.
		c.closeMu.Lock()
		c.connecting = false
		canceled := c.closed
		if !canceled {
			c.endSession(nil)
		}
		c.closeMu.Unlock()
		if !canceled {
			c.closeTransport()
		}
		c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection closed")
		c.closeHandlers()
	}
	return err
}

// connect runs one attempt for the initial caller or the recovery worker.
// The caller owns cleanup until startSession installs the reader.
func (c *Client) connect() error {
	c.setState(StateConnecting)
	c.setupDeadline = time.Now().Add(c.setupLimit)
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connecting",
		slog.String("addr", net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port))))
	if err := c.redial(); err != nil {
		return fmt.Errorf("%w: %w", ErrConnectionFailed, err)
	}
	if err := c.negotiateSecurity(); err != nil {
		return err
	}
	if err := c.joinSession(); err != nil {
		return err
	}
	return c.startSession()
}

// TLS and CredSSP versions the client pins, newest first, when CredSSP
// or TLS fails with the versions the server prefers.
var (
	tlsProbeVersions     = []uint16{tls.VersionTLS13, tls.VersionTLS12, tls.VersionTLS11, tls.VersionTLS10}
	credsspProbeVersions = []int{6, 3, 2}
)

// defaultSetupTimeout limits dialing and the TLS handshake.
const defaultSetupTimeout = 10 * time.Second

// defaultSetupLimit bounds a whole connection attempt, from dialing to
// the end of finalization, with room for a slow domain controller or
// license server and for the version probes.
const defaultSetupLimit = time.Minute

// redial replaces the connection with a new TCP connection to the
// server. The old one, if any, is closed; the server has usually closed
// it already. The new one carries the attempt's setup deadline.
func (c *Client) redial() error {
	if c.conn != nil {
		c.logCloseError(c.conn.Close())
	}
	deadline := time.Now().Add(c.setupTimeout)
	if c.setupDeadline.Before(deadline) {
		deadline = c.setupDeadline
	}
	ctx, cancel := context.WithDeadline(c.lifetime, deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := c.dialContext(ctx, "tcp", net.JoinHostPort(c.opts.Host, strconv.Itoa(c.opts.Port)))
	if err != nil {
		return err
	}
	if err := conn.SetDeadline(c.setupDeadline); err != nil {
		c.logCloseError(conn.Close())
		return err
	}
	// Close may have canceled a dial just as it succeeded.
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		c.logCloseError(conn.Close())
		return net.ErrClosed
	}
	c.conn, c.tlsConn = conn, nil
	c.tpktConn = tpkt.NewConn(conn, c.logTpkt)
	c.closeMu.Unlock()
	return nil
}

// closeTransport closes the TLS layer, which sends close_notify, and the
// TCP connection under it.
func (c *Client) closeTransport() {
	if c.tlsConn != nil {
		c.logCloseError(c.tlsConn.Close())
	}
	if c.conn != nil {
		c.logCloseError(c.conn.Close())
	}
}

// logCloseError records a failure to close the connection, other than
// closing it twice. The connection is gone either way, and a server that
// hung up first makes such failures routine.
func (c *Client) logCloseError(err error) {
	if err != nil && !errors.Is(err, net.ErrClosed) {
		c.log.LogAttrs(context.Background(), slog.LevelDebug, "closing the connection failed", slog.Any("err", err))
	}
}

// negotiateSecurity agrees on a security protocol and, for TLS or NLA,
// completes the TLS handshake and CredSSP authentication.
func (c *Client) negotiateSecurity() error {
	c.setState(StateX224Negotiation)
	if err := c.negotiateX224WithFallback(); err != nil {
		return err
	}
	if c.opts.RequireNLA && c.selectedProtocol != x224.ProtocolHybrid {
		return fmt.Errorf("%w: server did not select NLA", ErrNegotiationFailed)
	}
	if c.selectedProtocol == x224.ProtocolRDP {
		return nil
	}
	c.setState(StateTLSHandshake)
	err := c.upgradeTLS()
	if c.selectedProtocol != x224.ProtocolHybrid {
		return err
	}
	return c.authenticateNLA(err)
}

// authenticateNLA runs CredSSP over the connection the first TLS
// handshake opened, or counts that handshake's failure as the first
// attempt. Some servers fail at particular TLS or CredSSP versions, so
// failures retry over pinned versions. When every attempt fails and NLA
// is optional, the client reconnects with TLS alone.
func (c *Client) authenticateNLA(tlsErr error) error {
	err := tlsErr
	if err == nil {
		err = c.credsspAuth()
	}
	if err != nil && c.mayRetryAuth(err) {
		err = c.probeCredSSP(err)
	}
	if err == nil || !c.mayRetryAuth(err) || c.opts.RequireNLA {
		return err
	}
	c.log.LogAttrs(context.Background(), slog.LevelWarn, "all CredSSP attempts failed, falling back to TLS-only",
		slog.Any("lastError", err))
	return c.fallbackToTLS(err)
}

// requiresTLS reports whether Standard RDP Security is refused. A
// certificate verifier runs only in a TLS handshake.
func (c *Client) requiresTLS() bool {
	return c.opts.RequireTLS || c.opts.VerifyPeerCertificate != nil
}

// mayRetryAuth applies the same certificate, TLS and credential policy to
// version probes, TLS fallback and subsequent automatic reconnects.
func (c *Client) mayRetryAuth(err error) bool {
	if errors.Is(err, errCertificateRejected) || errors.Is(err, errTLSRequired) {
		return false
	}
	if errors.Is(err, nla.ErrCredentialsFatal) {
		return false
	}
	return !c.opts.SingleAuthAttempt || !errors.Is(err, nla.ErrCredentialsSent)
}

// probeCredSSP retries CredSSP on a new connection for each TLS version
// from 1.3 down and each CredSSP version from 6 down. It stops at the
// first success or at an error that forbids another attempt, and skips
// the rest of a TLS version whose handshake fails. err is the result
// so far, returned when no attempt replaces it.
func (c *Client) probeCredSSP(err error) error {
	defer func() { c.credsspVersion = 0 }()
	ctx := context.Background()
	for _, tlsVersion := range tlsProbeVersions {
		name := tls.VersionName(tlsVersion)
		for _, version := range credsspProbeVersions {
			c.log.LogAttrs(ctx, slog.LevelInfo, "retrying CredSSP", slog.String("tls", name), slog.Int("credsspVersion", version))
			if reconnErr := c.reconnectWithTLS(x224.ProtocolSSL|x224.ProtocolHybrid, tlsVersion, tlsVersion); reconnErr != nil {
				if !c.mayRetryAuth(reconnErr) {
					return reconnErr
				}
				c.log.LogAttrs(ctx, slog.LevelDebug, "TLS handshake failed", slog.String("tls", name), slog.Any("error", reconnErr))
				break
			}
			c.credsspVersion = version
			if err = c.credsspAuth(); err == nil || !c.mayRetryAuth(err) {
				return err
			}
		}
	}
	return err
}

// fallbackToTLS reconnects with TLS alone, first with the versions the
// server prefers, then pinned to each version from TLS 1.3 down. Keep
// the CredSSP failure unless a verifier refuses the new connection.
func (c *Client) fallbackToTLS(authErr error) error {
	for _, version := range append([]uint16{0}, tlsProbeVersions...) {
		if version != 0 {
			c.log.LogAttrs(context.Background(), slog.LevelInfo, "retrying TLS-only", slog.String("tls", tls.VersionName(version)))
		}
		if err := c.reconnectWithTLS(x224.ProtocolSSL, version, version); err == nil || !c.mayRetryAuth(err) {
			return err
		}
	}
	return authErr
}

// joinSession runs the MCS, security, licensing, capability and
// finalization phases in order.
func (c *Client) joinSession() error {
	for _, step := range []struct {
		state ConnectionState
		run   func() error
	}{
		{StateMCSConnect, c.mcsConnect},
		{StateMCSConnect, c.mcsErectDomain},
		{StateMCSConnect, c.mcsAttachUser},
		{StateMCSConnect, c.mcsJoinChannels},
		{StateSecurityExchange, c.securityExchange},
		// The Client Info PDU is required for standard RDP security.
		{StateSecurityExchange, c.sendClientInfo},
		{StateLicensing, c.handleLicensing},
		{StateCapabilities, c.handleCapabilitiesExchange},
		{StateFinalization, c.finalizeConnection},
	} {
		c.setState(step.state)
		if err := step.run(); err != nil {
			return err
		}
	}
	return nil
}

// startSessionIO switches from the overall setup deadline to individual
// write deadlines. Wait for any channel write started during setup before
// removing its deadline. The session reader has not started yet.
func (c *Client) startSessionIO() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	c.tpktConn.SetTCPConn(&sessionConn{Conn: c.tpktConn.GetTCPConn(), client: c, done: c.Done()})
	return nil
}

// startSession starts the receive loop and, when enabled, the heartbeat.
func (c *Client) startSession() error {
	if err := c.startSessionIO(); err != nil {
		return fmt.Errorf("%w: %w", ErrConnectionFailed, err)
	}
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return net.ErrClosed
	}
	// Accept another loss as soon as the reader starts. Only the next
	// notification has to wait for this one. Done closes immediately.
	c.connecting = false
	var announced chan struct{}
	if c.reconnecting {
		c.reconnecting = false
		announced = make(chan struct{})
		c.announced = announced
	}
	done := c.done
	c.connectedAt = time.Now()
	c.setState(StateConnected)

	c.receiveLoopDone = make(chan struct{})
	c.readerDone = done
	go c.receiveLoop()
	if c.opts.HeartbeatTimeout > 0 {
		c.lastReceived.Store(time.Now().UnixNano())
		c.timers.Go(c.keepAliveLoop)
		c.timers.Go(c.heartbeatLoop)
		c.timers.Go(c.stallLoop)
	}
	c.closeMu.Unlock()

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "connection established", slog.String("state", c.State().String()))
	if announced != nil {
		defer close(announced)
		select {
		case <-done: // The connection was lost before it could be announced.
			return nil
		default:
		}
		if fn := loadCallback(c, &c.onReconnected); fn != nil {
			fn()
		}
	}
	return nil
}

// negotiateX224WithFallback tries progressively weaker security protocols:
// TLS+NLA → TLS-only → legacy RDP Security. Each downgrade requires a fresh
// TCP connection because the server closes the socket on negotiation failure.
// [Options.RequireNLA] and a required TLS end the list sooner.
func (c *Client) negotiateX224WithFallback() error {
	// Protocol sets to try, in order of preference.
	attempts := []struct {
		protos uint32
		label  string
	}{
		{x224.ProtocolSSL | x224.ProtocolHybrid, "TLS+NLA"},
		{x224.ProtocolSSL, "TLS"},
		{x224.ProtocolRDP, "RDP Security"},
	}
	var exhausted error // why the list ends before the last one
	switch {
	case c.opts.RequireNLA:
		attempts = attempts[:1]
	case c.requiresTLS():
		attempts, exhausted = attempts[:2], errTLSRequired
	}

	var lastErr error
	for i, a := range attempts {
		if i > 0 {
			// The server closed the previous connection; open a new one.
			if err := c.redial(); err != nil {
				return fmt.Errorf("%w: reconnect for %s: %w", ErrConnectionFailed, a.label, err)
			}
		}

		err := c.negotiateX224(a.protos)
		if err == nil {
			return nil
		}
		lastErr = err

		// Only retry on negotiation failure; other errors (I/O, parse) are
		// fatal, and so is a server that selects the mode without TLS.
		if !errors.Is(err, ErrNegotiationFailed) || errors.Is(err, errTLSRequired) {
			return err
		}
		c.logX224.LogAttrs(context.Background(), slog.LevelInfo, "protocol rejected, trying fallback",
			slog.String("tried", a.label), slog.Any("err", err))
	}
	if exhausted != nil {
		return fmt.Errorf("%w: %w", lastErr, exhausted)
	}
	return lastErr
}

// negotiateX224 performs a single X.224 connection negotiation attempt with
// the given requested protocols bitmask. Every connection goes through it, so
// it refuses a server that selects Standard RDP Security, by name or by
// leaving out the negotiation record, where TLS is required.
func (c *Client) negotiateX224(requestedProtos uint32) error {
	c.logX224.LogAttrs(context.Background(), slog.LevelDebug, "sending X.224 connection request",
		slog.String("protocols", x224.ProtocolName(requestedProtos)))

	// Build Connection Request with RDP negotiation.
	// Always send Cookie: mstshash= routing token (MS-RDPBCGR 2.2.1.1).
	cookie := c.opts.Cookie
	if cookie == "" {
		cookie = c.opts.Username
	}
	cr := &x224.ConnectionRequest{
		DestRef:         0,
		SrcRef:          0,
		Class:           0,
		Cookie:          cookie,
		SendCookie:      true,
		RequestedProtos: requestedProtos,
	}

	c.requestedProtocols = requestedProtos
	crBytes := cr.Encode()
	if err := c.tpktConn.Write(crBytes); err != nil {
		return fmt.Errorf("failed to send X.224 CR: %w", err)
	}

	resp, err := c.tpktConn.Read()
	if err != nil {
		return fmt.Errorf("failed to read X.224 CC: %w", err)
	}

	cc, err := x224.DecodeConnectionConfirm(c.logX224, resp)
	if err != nil {
		return fmt.Errorf("failed to parse X.224 CC: %w", err)
	}

	if cc.Type == x224.TypeRDPNegFail {
		return fmt.Errorf("%w: %s", ErrNegotiationFailed, x224.FailureReason(cc.FailureCode))
	}

	if cc.SelectedProto == x224.ProtocolRDP && c.requiresTLS() {
		return fmt.Errorf("%w: the server selected Standard RDP Security: %w", ErrNegotiationFailed, errTLSRequired)
	}
	c.selectedProtocol = cc.SelectedProto
	// Setup retries can redial without resetting the whole session.
	// Only the current server's negotiation response grants support.
	c.extendedClientData = cc.Flags&x224.ExtendedClientDataSupported != 0
	c.logX224.LogAttrs(context.Background(), slog.LevelDebug, "server selected protocol",
		slog.String("protocol", x224.ProtocolName(c.selectedProtocol)))

	return nil
}

// upgradeTLS upgrades the connection to TLS. The handshake may take as
// long as dialing.
func (c *Client) upgradeTLS() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "upgrading to TLS")

	// RDP servers present self-signed certificates that no CA pool
	// accepts, so Go's chain check stays off. The application decides
	// trust with Options.VerifyPeerCertificate, which VerifyConnection
	// below calls. With NLA the client also sends the password only
	// after the server's pubKeyAuth proves that it knows the password's
	// hash and holds this TLS key.
	tlsConfig := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: self-signed RDP certificates; trust comes from VerifyPeerCertificate
		ServerName:         c.opts.Host,
		MinVersion:         tls.VersionTLS10, // Some RDP servers only support TLS 1.0
	}

	// Apply version overrides from TLS probing, or cap at 1.2 for CredSSP.
	if c.tlsMinVersion != 0 {
		tlsConfig.MinVersion = c.tlsMinVersion
	}
	if c.tlsMaxVersion != 0 {
		tlsConfig.MaxVersion = c.tlsMaxVersion
	} else if c.selectedProtocol == x224.ProtocolHybrid {
		// Cap TLS at 1.2 when CredSSP/NLA is selected. Some Windows servers
		// fail to process CredSSP over TLS 1.3 (MS-CSSP was designed for 1.2).
		tlsConfig.MaxVersion = tls.VersionTLS12
	}

	if verify := c.opts.VerifyPeerCertificate; verify != nil {
		// Unlike VerifyPeerCertificate, VerifyConnection also runs when a
		// session resumes.
		tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
			raw := make([][]byte, len(state.PeerCertificates))
			for i, cert := range state.PeerCertificates {
				raw[i] = cert.Raw
			}
			if err := verify(raw); err != nil {
				return fmt.Errorf("%w: %w", errCertificateRejected, err)
			}
			return nil
		}
	}

	tlsConn := tls.Client(c.conn, tlsConfig)
	ctx, cancel := context.WithTimeout(c.lifetime, c.setupTimeout)
	defer cancel()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrTLSFailed, err)
	}

	c.tlsConn = tlsConn
	c.tpktConn.SetTCPConn(tlsConn)

	state := tlsConn.ConnectionState()
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "TLS handshake complete", util.Hex4("version", state.Version), util.Hex4("cipher", state.CipherSuite))
	return nil
}

// reconnectWithTLS tears down the current connection and establishes a new
// TCP → X.224 → TLS connection with the given protocol request and TLS version
// constraints. Pass minVer=0,maxVer=0 to use defaults.
func (c *Client) reconnectWithTLS(x224Protos uint32, minVer, maxVer uint16) error {
	if err := c.redial(); err != nil {
		return fmt.Errorf("%w: reconnect: %w", ErrConnectionFailed, err)
	}

	c.setState(StateX224Negotiation)
	if err := c.negotiateX224(x224Protos); err != nil {
		return err
	}

	c.setState(StateTLSHandshake)
	c.tlsMinVersion = minVer
	c.tlsMaxVersion = maxVer
	return c.upgradeTLS()
}

// credsspAuth performs CredSSP/NLA authentication using NTLM over SPNEGO
// on the current TLS connection.
func (c *Client) credsspAuth() error {
	c.setState(StateCredSSPAuth)
	ver := c.credsspVersion
	if ver == 0 {
		ver = nla.MaxCredSSPVersion
	}
	c.logNla.LogAttrs(context.Background(), slog.LevelInfo, "CredSSP/NLA authentication", slog.Int("advertiseVersion", ver))
	if err := nla.Authenticate(c.tlsConn, c.logNla, c.opts.Host, c.opts.Domain, c.opts.Username, c.opts.Password, ver); err != nil {
		return fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	c.logNla.LogAttrs(context.Background(), slog.LevelInfo, "CredSSP authentication successful")
	return nil
}
