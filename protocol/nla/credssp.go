// Package nla implements Network Level Authentication: CredSSP
// (MS-CSSP) with NTLMv2 (MS-NLMP) wrapped in SPNEGO.
package nla

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // G501: Windows hashes channel bindings for NTLM with MD5
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// ErrCredentialsFatal is returned when the server rejects credentials
// with an NTSTATUS that will not succeed on retry (wrong password,
// locked account, etc.). Callers should stop probing and report the
// error immediately.
var ErrCredentialsFatal = errors.New("credentials rejected")

// ErrCredentialsSent marks a failure after the NTLM Authenticate message was
// sent. The server may have evaluated the password, so a retry can count as
// another failed logon toward account lockout. It wraps the underlying error.
var ErrCredentialsSent = errors.New("credentials sent")

// isFatalNTSTATUS returns true for error codes where retrying is pointless.
func isFatalNTSTATUS(code uint32) bool {
	switch code {
	case 0xC000006D, // STATUS_LOGON_FAILURE
		0xC000006A, // STATUS_WRONG_PASSWORD
		0xC0000064, // STATUS_NO_SUCH_USER
		0xC000006E, // STATUS_ACCOUNT_RESTRICTION
		0xC000006F, // STATUS_INVALID_LOGON_HOURS
		0xC0000070, // STATUS_INVALID_WORKSTATION
		0xC0000071, // STATUS_PASSWORD_EXPIRED
		0xC0000072, // STATUS_ACCOUNT_DISABLED
		0xC000015B, // STATUS_LOGON_TYPE_NOT_GRANTED
		0xC0000193, // STATUS_ACCOUNT_EXPIRED
		0xC0000224, // STATUS_PASSWORD_MUST_CHANGE
		0xC0000234: // STATUS_ACCOUNT_LOCKED_OUT
		return true
	}
	return false
}

// MaxCredSSPVersion is the highest CredSSP version we support.
// v6 = nonce-based pubKeyAuth (SHA-256); v2 = legacy echo.
const MaxCredSSPVersion = 6

// tsRequest is the top-level CredSSP structure (MS-CSSP 2.2.1).
// ErrorCode is 64 bits wide so that 32-bit builds accept a positive
// encoding of an NTSTATUS above 0x7FFFFFFF as 64-bit builds do; see
// [ntstatus].
type tsRequest struct {
	Version     int         `asn1:"explicit,tag:0"`
	NegoTokens  []negoToken `asn1:"explicit,optional,tag:1"`
	AuthInfo    []byte      `asn1:"explicit,optional,tag:2"`
	PubKeyAuth  []byte      `asn1:"explicit,optional,tag:3"`
	ErrorCode   int64       `asn1:"explicit,optional,tag:4"`
	ClientNonce []byte      `asn1:"explicit,optional,tag:5"`
}

// negoToken carries one SPNEGO token in a TSRequest.
type negoToken struct {
	Data []byte `asn1:"explicit,tag:0"`
}

// tsCredentials wraps the user's credentials for the final authInfo.
type tsCredentials struct {
	CredType    int    `asn1:"explicit,tag:0"`
	Credentials []byte `asn1:"explicit,tag:1"`
}

// tsPasswordCreds holds domain/user/password in the TSCredentials.
type tsPasswordCreds struct {
	DomainName []byte `asn1:"explicit,tag:0"`
	UserName   []byte `asn1:"explicit,tag:1"`
	Password   []byte `asn1:"explicit,tag:2"`
}

// Authenticate performs CredSSP/NLA authentication over a TLS
// connection. It runs the full CredSSP handshake using NTLMv2 wrapped in
// SPNEGO. advertiseVersion is the CredSSP version sent in the initial
// TSRequest; the actual version used is the minimum of this and the
// server's response. The hostname is used to construct the SPN for
// MsvAvTargetName in the NTLM TargetInfo.
func Authenticate(tlsConn *tls.Conn, log *slog.Logger, hostname, domain, username, password string, advertiseVersion int) (err error) {
	sent := false
	defer func() {
		if err != nil && sent {
			err = fmt.Errorf("%w: %w", ErrCredentialsSent, err)
		}
	}()
	ctx := context.Background()

	// TLS channel bindings (RFC 5929 tls-server-end-point) for
	// MsvAvChannelBindings in the NTLM TargetInfo (EPA support).
	cert := tlsConn.ConnectionState().PeerCertificates[0]
	cbHash := computeChannelBindingsHash(cert.Raw)
	log.LogAttrs(ctx, slog.LevelDebug, "TLS channel bindings computed",
		util.Bytes("cbHash", cbHash[:]),
		slog.String("certSigAlgo", cert.SignatureAlgorithm.String()))
	ntlm := &ntlmClient{
		domain:              domain,
		username:            username,
		password:            password,
		log:                 log,
		channelBindingsHash: cbHash,
		targetSPN:           "TERMSRV/" + hostname,
	}
	challenge, mechTypeList, version, err := exchangeNegotiate(tlsConn, ntlm, advertiseVersion, log)
	if err != nil {
		return err
	}
	authMsg, err := ntlm.authenticate(challenge)
	if err != nil {
		return fmt.Errorf("credssp: building authenticate: %w", err)
	}
	seal := newNTLMSeal(ntlm.exportedSessionKey, log)

	// mechListMIC = MAC(ExportedSessionKey, MechTypeList) with seqNum 0.
	// RFC 4178 5 requires it when the NTLM Authenticate carries a MIC,
	// which MsvAvFlags=0x02 in the TargetInfo announces.
	mechListMICSig := seal.makeSignature(mechTypeList)
	log.LogAttrs(ctx, slog.LevelDebug, "mechListMIC computed", util.Bytes("mic", mechListMICSig[:]), slog.Int("mechTypeListLen", len(mechTypeList)))
	// Reset the RC4 state after mechListMIC, per MS-NLMP. Sequence numbers
	// are not reset: pubKeyAuth uses seqNum 1, and the server advances its
	// own sequence number symmetrically.
	seal.seqNumServer++
	seal.resetCipherState(ntlm.exportedSessionKey)

	subjectPubKey, err := extractSubjectPublicKey(cert.RawSubjectPublicKeyInfo)
	if err != nil {
		return fmt.Errorf("credssp: extracting public key: %w", err)
	}
	log.LogAttrs(ctx, slog.LevelDebug, "TLS public key extracted", slog.Int("spkiBytes", len(cert.RawSubjectPublicKeyInfo)), slog.Int("pubKeyBytes", len(subjectPubKey)))
	spnegoResp := encodeNegTokenResp(authMsg, mechListMICSig[:])
	log.LogAttrs(ctx, slog.LevelDebug, "NTLM Authenticate built", slog.Int("authBytes", len(authMsg)), slog.Int("spnegoRespBytes", len(spnegoResp)))
	req := &tsRequest{Version: version, NegoTokens: []negoToken{{Data: spnegoResp}}}
	req.PubKeyAuth, req.ClientNonce = clientPubKeyAuth(seal, version, subjectPubKey, log)
	log.LogAttrs(ctx, slog.LevelDebug, "sending NTLM Authenticate + pubKeyAuth")
	sent = true
	if err := sendTSRequest(tlsConn, req); err != nil {
		return fmt.Errorf("credssp: sending authenticate: %w", err)
	}

	serverPubKeyAuth, serverMIC, err := readServerPubKeyAuth(tlsConn, req, log)
	if err != nil {
		return err
	}
	if err := checkServerMechListMIC(seal, ntlm.exportedSessionKey, mechTypeList, serverMIC, log); err != nil {
		return err
	}
	if err := verifyServerPubKeyAuth(seal, version, req.ClientNonce, subjectPubKey, serverPubKeyAuth); err != nil {
		return err
	}
	log.LogAttrs(ctx, slog.LevelDebug, "server pubKeyAuth verified")
	if err := sendCredentials(tlsConn, seal, version, domain, username, password, log); err != nil {
		return err
	}
	log.LogAttrs(ctx, slog.LevelDebug, "CredSSP handshake complete")
	return nil
}

// exchangeNegotiate sends the NTLM Negotiate message in SPNEGO and
// returns the server's NTLM challenge, the DER MechTypeList that the
// mechListMIC covers, and the CredSSP version both sides support: the
// lower of the client's and the server's (MS-CSSP 3.1.5).
func exchangeNegotiate(conn io.ReadWriter, ntlm *ntlmClient, advertiseVersion int, log *slog.Logger) (challenge, mechTypeList []byte, version int, err error) {
	ctx := context.Background()
	negotiateMsg := ntlm.negotiate()
	spnegoInit, mechTypeList := encodeNegTokenInit(negotiateMsg)
	req := &tsRequest{Version: advertiseVersion, NegoTokens: []negoToken{{Data: spnegoInit}}}
	reqBytes, _ := asn1.Marshal(*req)
	log.LogAttrs(ctx, slog.LevelDebug, "sending NTLM Negotiate",
		slog.Int("advertiseVersion", advertiseVersion), slog.Int("negoBytes", len(negotiateMsg)),
		slog.Int("tsRequestBytes", len(reqBytes)),
		util.Bytes("spnegoInit", spnegoInit),
		util.Bytes("tsRequest", reqBytes))
	if err := sendTSRequest(conn, req); err != nil {
		return nil, nil, 0, fmt.Errorf("credssp: sending negotiate: %w", err)
	}
	resp, err := readTSRequest(conn)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("credssp: reading challenge: %w", err)
	}
	log.LogAttrs(ctx, slog.LevelDebug, "received server challenge", slog.Int("serverVersion", resp.Version), slog.Int("negoTokens", len(resp.NegoTokens)), slog.Int("pubKeyAuthLen", len(resp.PubKeyAuth)), util.Hex8("errorCode", ntstatus(resp.ErrorCode)))
	if err := serverError(resp); err != nil {
		return nil, nil, 0, err
	}
	if len(resp.NegoTokens) == 0 {
		return nil, nil, 0, errors.New("credssp: no nego tokens in server response")
	}
	negState, challenge, _, err := decodeNegTokenResp(resp.NegoTokens[0].Data)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("credssp: decoding SPNEGO response: %w", err)
	}
	log.LogAttrs(ctx, slog.LevelDebug, "SPNEGO challenge decoded", slog.Int("negState", negState), slog.Int("challengeBytes", len(challenge)))
	if negState == spnegoReject {
		return nil, nil, 0, errors.New("credssp: SPNEGO negotiation rejected by server")
	}
	version = advertiseVersion
	if resp.Version > 0 && resp.Version < version {
		version = resp.Version
	}
	log.LogAttrs(ctx, slog.LevelDebug, "CredSSP version negotiated", slog.Int("negotiated", version), slog.Int("client", advertiseVersion), slog.Int("server", resp.Version))
	return challenge, mechTypeList, version, nil
}

// clientPubKeyAuth seals the client's proof that it talks to the TLS
// server's key. From CredSSP version 5 it is a SHA-256 hash over a fresh
// nonce, returned with it, and the public key; before, the public key
// itself.
func clientPubKeyAuth(seal *ntlmSeal, version int, subjectPubKey []byte, log *slog.Logger) (pubKeyAuth, nonce []byte) {
	ctx := context.Background()
	if version < 5 {
		pubKeyAuth = seal.seal(slices.Clone(subjectPubKey))
		log.LogAttrs(ctx, slog.LevelDebug, "pubKeyAuth computed (v2-v4 legacy)", slog.Int("sealedBytes", len(pubKeyAuth)))
		return pubKeyAuth, nil
	}
	nonce = make([]byte, 32)
	// crypto/rand.Read never returns an error: it crashes the program
	// instead.
	_, _ = rand.Read(nonce)
	hash := sha256.Sum256(slices.Concat([]byte("CredSSP Client-To-Server Binding Hash\x00"), nonce, subjectPubKey))
	log.LogAttrs(ctx, slog.LevelDebug, "pubKeyAuth hash input", util.Bytes("hashValue", hash[:]), util.Bytes("pubKey", subjectPubKey))
	pubKeyAuth = seal.seal(hash[:])
	log.LogAttrs(ctx, slog.LevelDebug, "pubKeyAuth computed (v5+ SHA-256 binding)", slog.Int("sealedBytes", len(pubKeyAuth)))
	return pubKeyAuth, nonce
}

// verifyServerPubKeyAuth unseals the server's pubKeyAuth and checks it:
// from CredSSP version 5 a SHA-256 hash over the client's nonce and the
// public key, before that the public key with its first byte plus one.
// A mismatch means that someone else's TLS key sits between the client
// and the server.
func verifyServerPubKeyAuth(seal *ntlmSeal, version int, nonce, subjectPubKey, sealed []byte) error {
	plain, err := seal.unseal(sealed)
	if err != nil {
		return fmt.Errorf("credssp: verifying server pubKeyAuth: %w", err)
	}
	var want []byte
	if version >= 5 {
		hash := sha256.Sum256(slices.Concat([]byte("CredSSP Server-To-Client Binding Hash\x00"), nonce, subjectPubKey))
		want = hash[:]
	} else if len(subjectPubKey) > 0 {
		want = slices.Clone(subjectPubKey)
		want[0]++
	}
	if want == nil || !hmac.Equal(plain, want) {
		return errors.New("credssp: server pubKeyAuth verification failed — possible MITM")
	}
	return nil
}

// sendCredentials sends the user's domain, name and password, sealed, as
// TSPasswordCreds in the final TSRequest.
func sendCredentials(w io.Writer, seal *ntlmSeal, version int, domain, username, password string, log *slog.Logger) error {
	passCreds, err := asn1.Marshal(tsPasswordCreds{
		DomainName: encodeUTF16LE(domain),
		UserName:   encodeUTF16LE(username),
		Password:   encodeUTF16LE(password),
	})
	if err != nil {
		return fmt.Errorf("credssp: encoding TSPasswordCreds: %w", err)
	}
	creds, err := asn1.Marshal(tsCredentials{CredType: 1, Credentials: passCreds}) // 1: TSPasswordCreds
	if err != nil {
		return fmt.Errorf("credssp: encoding TSCredentials: %w", err)
	}
	req := &tsRequest{Version: version, AuthInfo: seal.seal(creds)}
	log.LogAttrs(context.Background(), slog.LevelDebug, "sending sealed credentials", slog.Int("authInfoBytes", len(req.AuthInfo)))
	if err := sendTSRequest(w, req); err != nil {
		return fmt.Errorf("credssp: sending credentials: %w", err)
	}
	return nil
}

// serverError returns the error a TSRequest's errorCode reports, marked
// with [ErrCredentialsFatal] when retrying cannot help, or nil for 0.
func serverError(resp *tsRequest) error {
	if resp.ErrorCode == 0 {
		return nil
	}
	code := ntstatus(resp.ErrorCode)
	err := fmt.Errorf("credssp: server error 0x%08X %s", code, ntstatusName(code))
	if isFatalNTSTATUS(code) {
		return fmt.Errorf("%w: %w", ErrCredentialsFatal, err)
	}
	return err
}

// ntstatus returns the NTSTATUS in a TSRequest errorCode. Windows and
// FreeRDP encode it as a negative 32-bit INTEGER; a positive encoding of
// the same 32 bits is accepted too. Any other value is 0xFFFFFFFF.
func ntstatus(code int64) uint32 {
	if code >= math.MinInt32 && code < 0 {
		code += 1 << 32
	}
	if code < 0 || code > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(code)
}

// readServerPubKeyAuth reads the server's reply to the Authenticate
// message and returns the server's sealed pubKeyAuth and the mechListMIC
// of the SPNEGO token in its first reply, if any. Windows answers with
// its own pubKeyAuth. FreeRDP's server, which KDE's KRDP also uses, first
// answers with only its SPNEGO mechListMIC and returns the client's
// pubKeyAuth unchanged (or none). Sending the same sealed pubKeyAuth
// again then gets the server's own. Both sides' sealing state stays in
// step, because the server did not unseal the first copy.
func readServerPubKeyAuth(conn io.ReadWriter, sent *tsRequest, log *slog.Logger) (pubKeyAuth, mechListMIC []byte, err error) {
	resp, err := readPubKeyAuthReply(conn, log)
	if err != nil {
		return nil, nil, err
	}
	if mechListMIC, err = finalMechListMIC(resp); err != nil {
		return nil, nil, err
	}
	if !needsPubKeyAuthResend(resp, sent.PubKeyAuth) {
		return resp.PubKeyAuth, mechListMIC, nil
	}
	log.LogAttrs(context.Background(), slog.LevelDebug,
		"server completed SPNEGO without its pubKeyAuth, sending pubKeyAuth again")
	again := &tsRequest{Version: sent.Version, PubKeyAuth: sent.PubKeyAuth, ClientNonce: sent.ClientNonce}
	if err := sendTSRequest(conn, again); err != nil {
		return nil, nil, fmt.Errorf("credssp: resending pubKeyAuth: %w", err)
	}
	resp, err = readPubKeyAuthReply(conn, log)
	if err != nil {
		return nil, nil, err
	}
	if needsPubKeyAuthResend(resp, sent.PubKeyAuth) {
		return nil, nil, errors.New("credssp: server did not send its pubKeyAuth after the client resent pubKeyAuth")
	}
	return resp.PubKeyAuth, mechListMIC, nil
}

// finalMechListMIC returns the mechListMIC of the SPNEGO token in the
// server's reply to the Authenticate message, or nil when the reply has
// no token or the token has no mechListMIC.
func finalMechListMIC(resp *tsRequest) ([]byte, error) {
	if len(resp.NegoTokens) == 0 {
		return nil, nil
	}
	_, _, mic, err := decodeNegTokenResp(resp.NegoTokens[0].Data)
	if err != nil {
		return nil, fmt.Errorf("credssp: decoding the server's final SPNEGO token: %w", err)
	}
	return mic, nil
}

// checkServerMechListMIC verifies the server's mechListMIC when it sent
// one. A reply without one is accepted: the client offers only NTLM, so
// a changed mechanism list cannot downgrade the sign-in.
func checkServerMechListMIC(seal *ntlmSeal, exportedSessionKey [16]byte, mechTypeList, mic []byte, log *slog.Logger) error {
	ctx := context.Background()
	if mic == nil {
		log.LogAttrs(ctx, slog.LevelDebug, "server sent no mechListMIC")
		return nil
	}
	if err := seal.verifyServerMechListMIC(exportedSessionKey, mechTypeList, mic); err != nil {
		return fmt.Errorf("credssp: %w", err)
	}
	log.LogAttrs(ctx, slog.LevelDebug, "server mechListMIC verified")
	return nil
}

// needsPubKeyAuthResend reports whether a reply completes SPNEGO without
// the server's own pubKeyAuth: it carries a negotiation token, and its
// pubKeyAuth is missing or is the one the client sent.
func needsPubKeyAuthResend(resp *tsRequest, sentPubKeyAuth []byte) bool {
	if len(resp.NegoTokens) == 0 {
		return false
	}
	return len(resp.PubKeyAuth) == 0 || bytes.Equal(resp.PubKeyAuth, sentPubKeyAuth)
}

// readPubKeyAuthReply reads the server's reply after the client sent
// pubKeyAuth, turning a server error code into an error. A reply with
// neither pubKeyAuth nor a negotiation token is an error too.
func readPubKeyAuthReply(r io.Reader, log *slog.Logger) (*tsRequest, error) {
	ctx := context.Background()
	resp, err := readTSRequest(r)
	if err != nil {
		log.LogAttrs(ctx, slog.LevelError, "failed reading server pubKeyAuth", slog.String("error", err.Error()))
		return nil, fmt.Errorf("credssp: reading server pubKeyAuth: %w", err)
	}
	log.LogAttrs(ctx, slog.LevelDebug, "received server pubKeyAuth response",
		slog.Int("pubKeyAuthBytes", len(resp.PubKeyAuth)), slog.Int("negoTokens", len(resp.NegoTokens)),
		util.Hex8("errorCode", ntstatus(resp.ErrorCode)))
	if err := serverError(resp); err != nil {
		return nil, err
	}
	if len(resp.PubKeyAuth) == 0 && len(resp.NegoTokens) == 0 {
		return nil, errors.New("credssp: server did not send pubKeyAuth — authentication may have failed")
	}
	return resp, nil
}

// extractSubjectPublicKey parses a DER-encoded SubjectPublicKeyInfo and
// returns the raw SubjectPublicKey bytes: the BIT STRING content, the
// key-type-specific DER encoding without the algorithm OID wrapper.
// MS-CSSP 3.1.5 binds pubKeyAuth to these bytes, not the whole
// SubjectPublicKeyInfo.
func extractSubjectPublicKey(spki []byte) ([]byte, error) {
	var info struct {
		Algorithm asn1.RawValue
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(spki, &info); err != nil {
		return nil, fmt.Errorf("parsing SubjectPublicKeyInfo: %w", err)
	}
	return info.PublicKey.Bytes, nil
}

// readTSRequest reads a DER-encoded TSRequest from the TLS stream.
// CredSSP messages are sent directly over TLS without TPKT framing.
func readTSRequest(r io.Reader) (*tsRequest, error) {
	// Read ASN.1 tag + length
	var tagBuf [1]byte
	if _, err := io.ReadFull(r, tagBuf[:]); err != nil {
		return nil, fmt.Errorf("reading TSRequest tag: %w", err)
	}

	length, err := readDERLength(r)
	if err != nil {
		return nil, fmt.Errorf("reading TSRequest length: %w", err)
	}
	// NTLM CredSSP tokens are small; never allocate from an unchecked DER length.
	const maxTSRequestSize = 1024 * 1024
	if length < 0 || length > maxTSRequestSize {
		return nil, errors.New("credssp: TSRequest size exceeds limit")
	}

	// Read the full DER value
	value := make([]byte, length)
	if _, err := io.ReadFull(r, value); err != nil {
		return nil, fmt.Errorf("reading TSRequest body: %w", err)
	}

	// Rebuild the value with the shortest length encoding, which
	// asn1.Unmarshal requires even when the server used a longer one.
	full := asn1WrapExplicit(tagBuf[0], value)
	var req tsRequest
	if _, err := asn1.Unmarshal(full, &req); err != nil {
		return nil, fmt.Errorf("unmarshaling TSRequest: %w", err)
	}
	return &req, nil
}

// sendTSRequest marshals and writes a TSRequest to the TLS stream.
func sendTSRequest(w io.Writer, req *tsRequest) error {
	data, err := asn1.Marshal(*req)
	if err != nil {
		return fmt.Errorf("marshaling TSRequest: %w", err)
	}
	_, err = w.Write(data)
	return err
}

// readDERLength reads a DER length from the stream.
func readDERLength(r io.Reader) (int, error) {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	if b[0] < 0x80 {
		return int(b[0]), nil
	}
	numBytes := int(b[0] & 0x7F)
	if numBytes == 0 || numBytes > 4 {
		return 0, errors.New("DER length too large")
	}
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, err
	}
	length := 0
	for _, v := range buf {
		length = (length << 8) | int(v)
	}
	return length, nil
}

// computeChannelBindingsHash computes the MD5 hash of the
// gss_channel_bindings_struct containing the TLS server certificate hash
// per RFC 5929 (tls-server-end-point). This is used for
// MsvAvChannelBindings in the NTLM TargetInfo to support Extended
// Protection for Authentication (EPA).
//
// The hash input follows the gss_channel_bindings_struct layout (RFC 2744):
//
//	LE32(initiator_addrtype)       = 0
//	LE32(initiator_length)         = 0
//	LE32(acceptor_addrtype)        = 0
//	LE32(acceptor_length)          = 0
//	LE32(application_data_length)  = len("tls-server-end-point:" + certHash)
//	application_data               = "tls-server-end-point:" + SHA256(certDER)
//
// Note: only 5 LE32 fields are hashed (no offset fields), matching the
// gss_channel_bindings_struct serialization used by Windows SSPI
// (RFC 2743 1.1.6).
func computeChannelBindingsHash(certDER []byte) [16]byte {
	// Hash the certificate DER with SHA-256 per RFC 5929 4.1:
	// if the certificate's signature algorithm uses MD5 or SHA-1, use
	// SHA-256; otherwise use the certificate's hash algorithm.
	// SHA-256 is correct for the vast majority of certificates.
	certHash := sha256.Sum256(certDER)
	const prefix = "tls-server-end-point:"

	// The initiator and acceptor address types and lengths are zero; the
	// fifth word is the application data's length.
	var header [20]byte
	binary.LittleEndian.PutUint32(header[16:], uint32(len(prefix)+sha256.Size))
	h := md5.New() //nolint:gosec // G401: MsvAvChannelBindings holds an MD5 hash (MS-NLMP 2.2.2.1)
	h.Write(header[:])
	h.Write([]byte(prefix))
	h.Write(certHash[:])

	var result [16]byte
	copy(result[:], h.Sum(nil))
	return result
}

// ntstatusName returns a human-readable description for common NTSTATUS
// codes.
func ntstatusName(code uint32) string {
	switch code {
	case 0xC000006D:
		return "STATUS_LOGON_FAILURE (wrong username or password)"
	case 0xC000006E:
		return "STATUS_ACCOUNT_RESTRICTION"
	case 0xC000006F:
		return "STATUS_INVALID_LOGON_HOURS"
	case 0xC0000070:
		return "STATUS_INVALID_WORKSTATION"
	case 0xC0000071:
		return "STATUS_PASSWORD_EXPIRED"
	case 0xC0000072:
		return "STATUS_ACCOUNT_DISABLED"
	case 0xC000015B:
		return "STATUS_LOGON_TYPE_NOT_GRANTED"
	case 0xC0000193:
		return "STATUS_ACCOUNT_EXPIRED"
	case 0xC0000224:
		return "STATUS_PASSWORD_MUST_CHANGE"
	case 0xC0000234:
		return "STATUS_ACCOUNT_LOCKED_OUT"
	case 0x80090308:
		return "SEC_E_INVALID_TOKEN"
	case 0x80090311:
		return "SEC_E_NO_AUTHENTICATING_AUTHORITY"
	case 0x80090331:
		return "SEC_E_ALGORITHM_MISMATCH"
	default:
		return ""
	}
}
