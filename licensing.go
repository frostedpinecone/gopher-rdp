package rdp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/lic"
	"github.com/frostedpinecone/gopher-rdp/protocol/mcs"
	"github.com/frostedpinecone/gopher-rdp/protocol/sec"
)

// readLicensingPDU reads an MCS Send Data Indication, validates the channel
// and SEC_LICENSE_PKT flag, and returns the licensing preamble and body data.
func (c *Client) readLicensingPDU() (lic.Preamble, []byte, error) {
	channelID, userData, err := c.readDataPDU()
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	if channelID != c.ioChannelID {
		return lic.Preamble{}, nil, fmt.Errorf("%w: licensing PDU on unexpected channel %d (expected %d)",
			ErrLicensingFailed, channelID, c.ioChannelID)
	}

	hdr, licData, err := sec.DecodeBasicSecurityHeader(userData)
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	if hdr.Flags&sec.LicensePkt == 0 {
		return lic.Preamble{}, nil, fmt.Errorf("%w: expected SEC_LICENSE_PKT flag, got 0x%04X",
			ErrLicensingFailed, hdr.Flags)
	}

	if hdr.Flags&sec.Encrypt != 0 && c.crypto != nil {
		licData, err = c.crypto.Decrypt(licData)
		if err != nil {
			return lic.Preamble{}, nil, fmt.Errorf("%w: decrypting licensing PDU: %w", ErrLicensingFailed, err)
		}
	}

	preamble, body, err := lic.DecodePreamble(c.logLic, licData)
	if err != nil {
		return lic.Preamble{}, nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}

	return preamble, body, nil
}

// sendLicensingPDU wraps licensing data with a SEC_LICENSE_PKT header and
// sends it via MCS Send Data Request.
func (c *Client) sendLicensingPDU(data []byte) error {
	secHdr := sec.EncodeBasicSecurityHeader(sec.BasicSecurityHeader{
		Flags: sec.LicensePkt,
	})
	payload := make([]byte, len(secHdr)+len(data))
	copy(payload, secHdr)
	copy(payload[len(secHdr):], data)

	return c.writeMCSData(c.ioChannelID, payload)
}

// handleLicensing runs the licensing exchange (MS-RDPELE). Over TLS the
// server usually ends it at once with a STATUS_VALID_CLIENT error alert,
// meaning that no license is needed. A LICENSE_REQUEST starts the full
// handshake: the client asks for a new license, answers the server's
// platform challenge and receives the license.
func (c *Client) handleLicensing() error {
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "waiting for licensing PDU")
	body, done, err := c.nextLicensingPDU("at the start", lic.LicenseRequest)
	if done || err != nil {
		return err
	}
	keys, err := c.requestLicense(body)
	if err != nil {
		return err
	}
	body, done, err = c.nextLicensingPDU("after the new license request", lic.PlatformChallenge)
	if done || err != nil {
		return err
	}
	if err := c.answerPlatformChallenge(keys, body); err != nil {
		return err
	}
	_, done, err = c.nextLicensingPDU("after the challenge response", lic.NewLicense, lic.UpgradeLicense)
	if done || err != nil {
		return err
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "licensing complete")
	return nil
}

// nextLicensingPDU reads the next licensing message and returns its body
// when it has one of the wanted types. An error alert with
// STATUS_VALID_CLIENT ends the exchange with done set; any other alert
// or message type fails it. stage names the step in errors and logs.
func (c *Client) nextLicensingPDU(stage string, want ...byte) (body []byte, done bool, err error) {
	preamble, body, err := c.readLicensingPDU()
	if err != nil {
		return nil, false, err
	}
	if slices.Contains(want, preamble.MsgType) {
		return body, false, nil
	}
	if preamble.MsgType != lic.ErrorAlert {
		return nil, false, fmt.Errorf("%w: unexpected licensing message type 0x%02X %s",
			ErrLicensingFailed, preamble.MsgType, stage)
	}
	alert, err := lic.DecodeErrorAlert(body)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if alert.ErrorCode != lic.StatusValidClient {
		return nil, false, fmt.Errorf("%w: server error alert %s: code=0x%08X transition=0x%08X",
			ErrLicensingFailed, stage, alert.ErrorCode, alert.StateTransition)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "licensing: STATUS_VALID_CLIENT (no license required)",
		slog.String("stage", stage))
	return nil, true, nil
}

// requestLicense answers a LICENSE_REQUEST with a NEW_LICENSE_REQUEST.
// Its pre-master secret is encrypted with the license server's public
// key, and both sides derive the returned licensing keys from it.
func (c *Client) requestLicense(body []byte) (*lic.LicenseCrypto, error) {
	request, err := lic.DecodeLicenseRequest(body)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing license request of %d bytes: %w", ErrLicensingFailed, len(body), err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "received LICENSE_REQUEST",
		slog.Int("serverCertLen", len(request.ServerCert)),
		slog.Int("scopeCount", len(request.ScopeList)))
	serverCert, err := sec.DecodeServerCertificate(request.ServerCert)
	if err != nil {
		return nil, fmt.Errorf("%w: decoding license server certificate of %d bytes: %w",
			ErrLicensingFailed, len(request.ServerCert), err)
	}
	clientRandom := make([]byte, 32)
	preMasterSecret := make([]byte, 48)
	// crypto/rand.Read never returns an error: it crashes the program
	// instead.
	_, _ = rand.Read(clientRandom)
	_, _ = rand.Read(preMasterSecret)
	encrypted := sec.RSAEncrypt(preMasterSecret, &serverCert.PublicKey)
	newLicense, err := lic.EncodeNewLicenseRequest(clientRandom, encrypted, c.opts.Username, mcs.DefaultClientName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if err := c.sendLicensingPDU(newLicense); err != nil {
		return nil, fmt.Errorf("%w: sending new license request: %w", ErrLicensingFailed, err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "sent NEW_LICENSE_REQUEST")
	return lic.DeriveLicenseKeys(preMasterSecret, clientRandom, request.ServerRandom), nil
}

// answerPlatformChallenge decrypts the server's platform challenge and
// answers with the challenge response data and the client's hardware
// ID, both encrypted, and a MAC over the two. A wrong MAC on the
// challenge is only logged, because some servers send non-conforming
// ones.
func (c *Client) answerPlatformChallenge(keys *lic.LicenseCrypto, body []byte) error {
	pc, err := lic.DecodePlatformChallenge(body)
	if err != nil {
		return fmt.Errorf("%w: parsing platform challenge: %w", ErrLicensingFailed, err)
	}
	challenge := keys.Decrypt(pc.EncryptedChallenge.Data)
	if !bytes.Equal(pc.MACData, keys.MAC(challenge)) {
		c.logLic.LogAttrs(context.Background(), slog.LevelWarn, "platform challenge MAC mismatch (continuing)")
	}
	// The hardware ID is the platform ID followed by four zero words,
	// which identify an anonymous client.
	hwid := binary.LittleEndian.AppendUint32(make([]byte, 0, 20), lic.ClientPlatformID)
	hwid = append(hwid, make([]byte, 16)...)
	// The challenge comes from a blob of at most 65535 bytes, so neither
	// encoder can fail here.
	data, err := lic.EncodeChallengeResponseData(challenge)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	response, err := lic.EncodePlatformChallengeResponse(keys.Encrypt(data), keys.Encrypt(hwid),
		keys.MAC(slices.Concat(data, hwid)))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrLicensingFailed, err)
	}
	if err := c.sendLicensingPDU(response); err != nil {
		return fmt.Errorf("%w: sending platform challenge response: %w", ErrLicensingFailed, err)
	}
	c.logLic.LogAttrs(context.Background(), slog.LevelDebug, "sent PLATFORM_CHALLENGE_RESPONSE")
	return nil
}
