package rdp

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"

	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
	"github.com/frostedpinecone/gopher-rdp/protocol/tpkt"
	"github.com/frostedpinecone/gopher-rdp/protocol/x224"
)

// securityExchange handles the Security Exchange phase.
// With TLS (ProtocolSSL or ProtocolHybrid), this is a no-op since the
// TLS layer already provides encryption. With Standard RDP Security
// (ProtocolRDP), it parses the server certificate, RSA-encrypts a client
// random, sends the Security Exchange PDU, and derives session keys.
func (c *Client) securityExchange() error {
	if c.selectedProtocol != x224.ProtocolRDP {
		// Enhanced RDP Security (TLS/NLA): client random is 32 zero bytes
		// for auto-reconnect HMAC calculation (MS-RDPBCGR 5.5).
		c.clientRandom = [32]byte{}
		c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange (no-op with TLS)")
		return nil
	}

	c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange (Standard RDP Security)")

	// Generate 32-byte client random for Security Exchange + auto-reconnect.
	if _, err := rand.Read(c.clientRandom[:]); err != nil {
		return fmt.Errorf("%w: generating client random: %w", ErrSecurityExchangeFailed, err)
	}

	if c.serverSec == nil || len(c.serverSec.RawData) == 0 {
		return fmt.Errorf("%w: no server security data", ErrSecurityExchangeFailed)
	}

	// Parse server certificate and extract RSA public key
	blob, err := sec.DecodeServerSecurityBlob(c.serverSec.RawData)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSecurityExchangeFailed, err)
	}

	// RSA encrypt the client random with the server's public key
	encryptedRandom := sec.RSAEncrypt(c.clientRandom[:], &blob.Certificate.PublicKey)

	// Build and send Security Exchange PDU
	exchangeData, err := sec.EncodeSecurityExchange(encryptedRandom)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSecurityExchangeFailed, err)
	}
	if err := c.writeMCSData(c.ioChannelID, exchangeData); err != nil {
		return fmt.Errorf("%w: sending security exchange: %w", ErrSecurityExchangeFailed, err)
	}

	// Derive session keys
	crypto, err := sec.NewRDPCrypto(c.clientRandom[:], blob.ServerRandom, c.serverSec.EncryptionMethod, c.logSec)
	if err != nil {
		return fmt.Errorf("%w: deriving keys: %w", ErrSecurityExchangeFailed, err)
	}
	c.crypto = crypto

	c.logSec.LogAttrs(context.Background(), slog.LevelInfo, "Security Exchange complete", slog.Int("method", int(c.serverSec.EncryptionMethod)))
	return nil
}

// perfFlags returns the Client Info performance flags for the display
// and audio options.
func (c *Client) perfFlags() uint32 {
	var flags uint32
	if !c.opts.Wallpaper {
		flags |= sec.PerfDisableWallpaper
	}
	if !c.opts.FullWindowDrag {
		flags |= sec.PerfDisableFullWindowDrag
	}
	if !c.opts.MenuAnimations {
		flags |= sec.PerfDisableMenuAnimations
	}
	if !c.opts.Theming {
		flags |= sec.PerfDisableTheming
	}
	if !c.opts.CursorShadow {
		flags |= sec.PerfDisableCursorShadow
	}
	if !c.opts.CursorSettings {
		flags |= sec.PerfDisableCursorSettings
	}
	if c.opts.FontSmoothing {
		flags |= sec.PerfEnableFontSmoothing
	}
	if c.opts.DesktopComposition {
		flags |= sec.PerfEnableDesktopComposit
	}
	if c.opts.AudioOut == nil && !c.opts.RemoteAudio {
		flags |= sec.PerfDisablePlaybackSounds
	}
	return flags
}

// sendClientInfo sends the Client Info PDU, encrypted under Standard RDP
// Security and behind a basic security header under TLS. With RequireNLA
// it leaves out the password, which CredSSP has already delivered, and
// with it automatic logon.
func (c *Client) sendClientInfo() error {
	c.log.LogAttrs(context.Background(), slog.LevelInfo, "sending Client Info PDU")

	password := c.opts.Password
	if c.opts.RequireNLA {
		password = ""
	}
	info := &sec.ClientInfo{
		Domain:              c.opts.Domain,
		Username:            c.opts.Username,
		Password:            password,
		PerfFlags:           c.perfFlags(),
		AudioInput:          c.opts.AudioIn != nil,
		RemoteAudio:         c.opts.RemoteAudio,
		NoAudioPlayback:     c.opts.AudioOut == nil && !c.opts.RemoteAudio,
		AutoReconnectCookie: c.arcCookie,
	}
	infoData, err := sec.EncodeClientInfo(info)
	if err != nil {
		return fmt.Errorf("encoding client info: %w", err)
	}

	var payload []byte
	if c.crypto != nil {
		// Standard RDP Security: encrypt and prepend security header
		payload = c.crypto.Encrypt(infoData, sec.InfoPkt|sec.Encrypt)
	} else {
		// TLS mode: prepend basic security header (SEC_INFO_PKT, no encryption)
		payload = make([]byte, 4+len(infoData))
		binary.LittleEndian.PutUint16(payload[0:2], sec.InfoPkt)
		binary.LittleEndian.PutUint16(payload[2:4], 0)
		copy(payload[4:], infoData)
	}

	if err := c.writeMCSData(c.ioChannelID, payload); err != nil {
		return fmt.Errorf("sending client info: %w", err)
	}

	c.log.LogAttrs(context.Background(), slog.LevelInfo, "Client Info PDU sent")
	return nil
}

// readDecryptedPDU reads an MCS Send Data Indication and, if Standard RDP
// Security is active, strips the security header and decrypts the payload.
func (c *Client) readDecryptedPDU() (channelID uint16, payload []byte, err error) {
	// Setup and recovery also read here, before startSession assigns
	// readerDone. Use the lifetime of the attempt making these reads.
	done := c.Done()
	// Loop to handle fast-path packets that arrive interleaved with slow-path.
	// Fast-path updates are dispatched inline; the loop continues until a
	// slow-path PDU arrives (MS-RDPBCGR 3.2.5.1).
	for {
		pktType, actionByte, data, err := c.readPacket(done)
		if err != nil {
			return 0, nil, fmt.Errorf("reading packet: %w", err)
		}

		if pktType == tpkt.PacketFastPath {
			// Dispatch fast-path update inline (same as receiveLoop)
			if err := c.handleFastPathPDU(actionByte, data); err != nil {
				return 0, nil, err
			}
			continue
		}

		// Slow-path TPKT packet
		mcsPayload, err := c.decodeMCS(data)
		if err != nil {
			return 0, nil, err
		}

		channelID, userData, err := mcs.DecodeSendDataIndication(c.logMcs, mcsPayload)
		if err != nil {
			return 0, nil, fmt.Errorf("decoding MCS SDI: %w", err)
		}

		// Decrypt (centralized, matching receiveLoop)
		userData = c.decryptSlowPath(userData)
		if userData == nil {
			return 0, nil, fmt.Errorf("decryption failed")
		}

		return channelID, userData, nil
	}
}

// decryptSlowPath strips the TS_SECURITY_HEADER and decrypts the payload
// when Standard RDP Security is active. Must be called for ALL channels
// so the RC4 stream stays in sync (MS-RDPBCGR 5.3.6).
func (c *Client) decryptSlowPath(data []byte) []byte {
	if c.crypto == nil || len(data) < 4 {
		return data
	}
	flags := binary.LittleEndian.Uint16(data[0:2])
	rest := data[4:] // skip security header (flags + flagsHi)
	if flags&(sec.Encrypt|sec.RedirectionPkt) != 0 {
		var err error
		rest, err = c.crypto.Decrypt(rest)
		if err != nil {
			c.logSec.LogAttrs(context.Background(), slog.LevelError, "slow-path decrypt error", slog.Any("err", err))
			return nil
		}
	}
	return rest
}
