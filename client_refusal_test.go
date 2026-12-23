package rdp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
	"github.com/frostedpinecone/gopher-rdp/protocol/nla"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/urbdrc"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// TestConnectRejectsCertificate checks that a verifier can stop even a
// later probe. Only the indicated certificate is refused. A subsequent
// connection would pass the verifier.
func TestConnectRejectsCertificate(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rejectCheck int
		wantDials   int
	}{
		{"NLA", 1, 1},
		{"NLA probe", 2, 2},
		// Seven successful handshakes and two unsupported versions
		// precede the first TLS-only connection.
		{"TLS fallback", 8, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeServer(t, nlaPolicy)
			refusal := errors.New("certificate refused")
			checks := 0
			got, err := connectAttempts(t, s, false, func(o *Options) {
				o.VerifyPeerCertificate = func([][]byte) error {
					checks++
					if checks == tc.rejectCheck {
						return refusal
					}
					return nil
				}
			})
			if checks != tc.rejectCheck || len(got) != tc.wantDials || !got[len(got)-1].closed ||
				!errors.Is(err, ErrTLSFailed) || !errors.Is(err, refusal) {
				t.Fatalf("refused certificate %d, got %d checks, %d connections and %v", tc.rejectCheck, checks, len(got), err)
			}
		})
	}
}

// checkRefusal waits beyond both possible retries and checks the only
// notification the application received, including its original cause.
func checkRefusal(t *testing.T, c *Client, reported *[]error, want error) error {
	t.Helper()
	time.Sleep(7 * time.Second)
	synctest.Wait()
	if len(*reported) != 1 || !errors.Is((*reported)[0], want) {
		t.Errorf("disconnects %v, want one wrapping %v", *reported, want)
		return nil
	}
	if c.reconnecting || c.State() != StateDisconnected {
		t.Errorf("after refusal: reconnecting=%t, state=%v", c.reconnecting, c.State())
	}
	select {
	case <-c.Done():
	default:
		t.Error("connection still open after refusal")
	}
	return (*reported)[0]
}

// TestReconnectRefusal runs the full retry loop with the same X.224,
// TLS and CredSSP peer the initial connection tests use. The peer sees
// only in-memory connections, and no credentials are needed.
func TestReconnectRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tlsOnly    bool
		rejectCert int
		rejectAuth int
		oldMode    bool // the server selects Standard RDP Security
	}{
		{name: "no TLS", oldMode: true},
		{name: "TLS", tlsOnly: true, rejectCert: 1},
		{name: "NLA", rejectCert: 1},
		{name: "probe", rejectCert: 2},
		{name: "credentials", rejectAuth: 1},
		{name: "credentials on probe", rejectAuth: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &fakeServer{t: t, cert: rdptest.Certificate(t), policy: nlaPolicy, rejectAt: tc.rejectAuth}
				if tc.tlsOnly {
					s.policy = func(uint32) (uint32, bool) { return x224.ProtocolSSL, true }
				}
				wantDials := tc.rejectAuth + tc.rejectCert
				if tc.oldMode {
					s.policy = func(uint32) (uint32, bool) { return x224.ProtocolRDP, true }
					wantDials = 1
				}
				dials := 0
				peers := make(chan net.Conn)
				defer close(peers)
				go func() {
					for peer := range peers {
						s.handle(peer)
						peer.Close()
					}
				}()
				c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
					dials++
					if dials > wantDials {
						return nil, io.EOF
					}
					conn, peer := net.Pipe()
					peers <- peer
					return conn, nil
				})
				c.opts.MaxReconnectAttempts = 2
				want, phase := nla.ErrCredentialsFatal, ErrAuthFailed
				checks := 0
				if tc.oldMode {
					want, phase = errTLSRequired, ErrNegotiationFailed
					c.opts.RequireTLS = true
				}
				if tc.rejectCert > 0 {
					want, phase = errors.New("verifier rejected server"), ErrTLSFailed
					c.opts.VerifyPeerCertificate = func([][]byte) error {
						checks++
						if checks == tc.rejectCert {
							return want
						}
						return nil
					}
				}
				var reported []error
				c.OnDisconnect(func(err error) { reported = append(reported, err) })
				c.handleDisconnect(ErrHeartbeatTimeout)
				time.Sleep(3 * time.Second)
				synctest.Wait()
				err := checkRefusal(t, c, &reported, want)
				if checks != tc.rejectCert || (tc.rejectAuth != 0 && s.credssp != tc.rejectAuth) {
					t.Fatalf("missed refusal: %d certificate checks and %d CredSSP requests", checks, s.credssp)
				}
				if dials != wantDials || !errors.Is(err, phase) {
					t.Errorf("got %d dials and %v, want %d dials and %v", dials, err, wantDials, phase)
				}
			})
		})
	}
}

// TestReconnectSingleAuthAttempt injects the error CredSSP returns
// after credentials reached the peer but its reply never arrived.
func TestReconnectSingleAuthAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := fmt.Errorf("%w: %w: %w", ErrAuthFailed, nla.ErrCredentialsSent, io.ErrUnexpectedEOF)
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			return nil, lost
		})
		c.opts.MaxReconnectAttempts = 2
		c.opts.SingleAuthAttempt = true
		var reported []error
		c.OnDisconnect(func(err error) { reported = append(reported, err) })
		c.handleDisconnect(io.EOF)
		time.Sleep(3 * time.Second)
		checkRefusal(t, c, &reported, lost)
		if dials != 1 {
			t.Errorf("repeated a single authentication attempt, got %d dials", dials)
		}
	})
}

// TestReconnectAfterTLSLoss contrasts a dropped TLS handshake with a
// verifier rejection. A second connection can still reach the desktop.
func TestReconnectAfterTLSLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, stalled := net.Pipe()
		second, peer := net.Pipe()
		defer peer.Close()
		dials := 0
		c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
			dials++
			if dials == 1 {
				return first, nil
			}
			return second, nil
		})
		c.opts.Clipboard = false
		c.opts.MaxReconnectAttempts = 2
		c.opts.SingleAuthAttempt = true
		checks, recovered := 0, 0
		c.opts.VerifyPeerCertificate = func([][]byte) error {
			checks++
			return nil
		}
		c.OnDisconnect(func(err error) { t.Errorf("gave up on an interrupted TLS handshake: %v", err) })
		c.OnReconnected(func() {
			recovered++
			c.Close()
		})
		c.handleDisconnect(ErrHeartbeatTimeout)
		stalled.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := rdptest.ReadTPKT(stalled); err != nil {
			t.Fatal(err)
		}
		if _, err := stalled.Write(rdptest.Confirm(x224.ProtocolSSL, true)); err != nil {
			t.Fatal(err)
		}
		if _, err := stalled.Read(make([]byte, 65536)); err != nil || c.State() != StateTLSHandshake {
			t.Fatalf("expected a pending TLS handshake, got %v, %v", c.State(), err)
		}
		stalled.Close()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if dials != 2 {
			t.Fatalf("got %d dials after the interrupted TLS handshake, want 2", dials)
		}
		server := rdptest.Handshake(t, peer)
		if _, err := server.Write(fontMapPDU.data); err != nil {
			t.Fatal(err)
		}
		if !waitClosed(server) {
			t.Error("recovered socket did not close")
		}
		synctest.Wait()
		if dials != 2 || checks != 1 || recovered != 1 {
			t.Errorf("got %d dials, %d certificate checks and %d recoveries", dials, checks, recovered)
		}
	})
}

// Server messages that end or redirect a session. The enhanced redirect
// names host "B" and session 5, distinct from the original client.
var (
	serverDisconnect = rdptest.DataTPDU([]byte{0x21, 0x80})
	serverRedirect   = rdptest.SendData(1003, []byte{
		28, 0, 0x1a, 0, 0xea, 3, 0, 0, 0, 4, 20, 0, 5, 0, 0, 0,
		1, 0, 0, 0, 4, 0, 0, 0, 'B', 0, 0, 0,
	})
)

// TestServerEndsSession sends a disconnect or redirect just before or
// after finalization. Neither case should reconnect to the old host.
func TestServerEndsSession(t *testing.T) {
	for _, tc := range []struct {
		name   string
		packet []byte
		want   error
		detail string
	}{
		{"disconnect", serverDisconnect, ErrDisconnected, "reason=3"},
		{"logoff", errorInfoPDU(2, 0).data, ErrDisconnected, "ERRINFO_RPC_INITIATED_LOGOFF"},
		{"redirect", serverRedirect, ErrServerRedirect, "B"},
	} {
		for _, stage := range []string{"active", "finalizing"} {
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					conn, peer := net.Pipe()
					defer peer.Close()
					dials, starts := 0, 0
					c := reconnectClient(t, func(context.Context, string, string) (net.Conn, error) {
						dials++
						if dials == 1 && stage == "finalizing" {
							return conn, nil
						}
						return nil, io.EOF
					})
					c.opts.Clipboard = false
					c.opts.MaxReconnectAttempts = 2
					var reported []error
					c.OnDisconnect(func(err error) { reported = append(reported, err) })
					c.OnReconnecting(func() { starts++ })
					server := peer
					wantDials := 0
					if stage == "active" {
						c.conn, c.tpktConn = conn, tpkt.NewConn(conn, discardLogger)
						c.ioChannelID = 1003
						c.receiveLoopDone = make(chan struct{})
						go c.receiveLoop()
						server.SetDeadline(time.Now().Add(5 * time.Second))
					} else {
						c.handleDisconnect(io.EOF)
						server = rdptest.Handshake(t, peer)
						wantDials = 1
					}
					synctest.Wait()
					device := &closingUSBDevice{}
					c.urbdrcHandler = urbdrc.NewHandler(func(uint32, []byte) error { return nil }, discardLogger)
					c.urbdrcHandler.AddDevice(device)
					if _, err := server.Write(tc.packet); err != nil {
						t.Fatal(err)
					}
					server.SetReadDeadline(time.Now().Add(time.Second))
					if !waitClosed(server) {
						t.Error("server did not see the client close")
					}
					peer.Close()
					err := checkRefusal(t, c, &reported, tc.want)
					if tc.name == "disconnect" {
						reason, ok := errors.AsType[*MCSDisconnectError](c.DisconnectCause())
						if !ok || reason.Reason != 3 {
							t.Errorf("lost MCS disconnect reason: %v", c.DisconnectCause())
						}
					}
					if device.closed != 1 {
						t.Errorf("closed redirected device %d times", device.closed)
					}
					if dials != wantDials || starts != wantDials || err == nil || !strings.Contains(err.Error(), tc.detail) {
						t.Errorf("got %d dials, %d recovery starts, %v", dials, starts, err)
					}
					if errors.Is(tc.want, ErrServerRedirect) {
						redirect, ok := errors.AsType[*RedirectError](err)
						if !ok || redirect.Info.Server != "B" || redirect.Info.SessionID != 5 {
							t.Errorf("lost redirect target: %v", err)
						}
					}
				})
			})
		}
	}
}

// TestHeartbeatTerminalCleanup models a reader inside a channel handler
// when a heartbeat timeout ends a session with recovery disabled.
func TestHeartbeatTerminalCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLiveSession(t)
		c := s.c
		c.receiveLoopDone = make(chan struct{})
		var reported []error
		c.OnDisconnect(func(err error) { reported = append(reported, err) })
		go c.handleDisconnect(ErrHeartbeatTimeout)
		synctest.Wait()
		if !waitClosed(s.server) {
			t.Error("did not interrupt the old socket")
		}
		if s.usb.closed != 0 {
			t.Error("released a device during dispatch")
		}
		close(c.receiveLoopDone)
		checkRefusal(t, c, &reported, ErrHeartbeatTimeout)
		if s.usb.closed != 1 || openFiles(t, s.drive) > 0 {
			t.Error("terminal disconnect left a device or file open")
			c.closeHandlers()
		}
	})
}

// TestSetupDisconnect preserves a server disconnect in place of each
// expected MCS response, license or Demand Active PDU.
func TestSetupDisconnect(t *testing.T) {
	for _, stage := range []string{"connect", "attach", "join", "license", "capabilities", "redirect", "reactivation"} {
		t.Run(stage, func(t *testing.T) {
			c, conn := captureClient()
			c.log, c.logPdu, c.logLic = discardLogger, discardLogger, discardLogger
			conn.input.Reset(serverDisconnect)
			want := ErrDisconnected
			var err error
			switch stage {
			case "connect":
				_, _, _, err = c.readConnectResponse()
			case "attach":
				err = c.mcsAttachUser()
			case "join":
				err = c.mcsJoinChannel(1003)
			case "license":
				_, _, err = c.readLicensingPDU()
			case "capabilities":
				err = c.handleCapabilitiesExchange()
			case "redirect":
				conn.input.Reset(serverRedirect)
				want = ErrServerRedirect
				err = c.handleCapabilitiesExchange()
			case "reactivation":
				// Deactivate All, followed by a standard redirect in
				// place of the next Demand Active.
				conn.input.Reset(rdptest.SendData(1003, []byte{
					20, 0, 0x14, 0, 0xea, 3, 0, 0, 1, 0, 0, 0, 4, 0, 0, 0, 'C', 0, 0, 0,
				}))
				want = ErrServerRedirect
				err = c.handleSlowPathPDU([]byte{6, 0, 0x16, 0, 0xea, 3})
			}
			if !errors.Is(err, want) {
				t.Fatalf("%s returned %v, want %v", stage, err, want)
			}
		})
	}
}

// FuzzSessionOutcome checks that only Set Error Info with a nonzero
// code ends a session. The same bytes in another uncompressed Share
// Data PDU must still reach the appropriate handler.
func FuzzSessionOutcome(f *testing.F) {
	f.Add(byte(47), []byte{2, 0, 0, 0})
	f.Add(byte(47), []byte{0, 0, 0, 0})
	f.Add(byte(47), []byte{2, 0, 0})
	f.Add(byte(2), []byte{2, 0, 0, 0})
	f.Fuzz(func(t *testing.T, kind byte, body []byte) {
		if len(body) > 65535-18 {
			return
		}
		c := &Client{logPdu: discardLogger}
		_, got, _, err := c.decodeSharePDU(rdptest.SharePDU(kind, 0, body))
		if kind == 47 && len(body) >= 4 && binary.LittleEndian.Uint32(body) != 0 {
			if !errors.Is(err, ErrDisconnected) {
				t.Fatalf("server disconnect returned %v", err)
			}
		} else if err != nil || got != kind {
			t.Fatalf("type %d returned %d and %v", kind, got, err)
		}
	})
}
