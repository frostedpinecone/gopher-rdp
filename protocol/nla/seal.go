package nla

import (
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // G501: NTLMv2 (MS-NLMP) is defined with MD5 and HMAC-MD5
	"crypto/rc4" //nolint:gosec // G503: NTLM key exchange and sealing (MS-NLMP) are defined with RC4
	"encoding/binary"
	"errors"
	"log/slog"
)

// ntlmSeal provides NTLM SEAL/SIGN operations with Extended Session Security.
// RC4 cipher handles are persistent (NOT reset between messages) per the spec.
type ntlmSeal struct {
	clientSignKey [16]byte
	serverSignKey [16]byte
	clientSeal    *rc4.Cipher
	serverSeal    *rc4.Cipher
	seqNumClient  uint32
	seqNumServer  uint32
	log           *slog.Logger
}

// newNTLMSeal derives signing/sealing keys from the ExportedSessionKey
// and initializes persistent RC4 cipher handles.
func newNTLMSeal(exportedSessionKey [16]byte, log *slog.Logger) *ntlmSeal {
	s := &ntlmSeal{}
	s.log = log

	// Derive keys per MS-NLMP 3.4.4
	// ClientSigningKey = MD5(ExportedSessionKey || "session key to client-to-server signing key magic constant\0")
	s.clientSignKey = deriveKey(exportedSessionKey[:],
		"session key to client-to-server signing key magic constant\x00")
	s.serverSignKey = deriveKey(exportedSessionKey[:],
		"session key to server-to-client signing key magic constant\x00")

	clientSealKey := deriveKey(exportedSessionKey[:],
		"session key to client-to-server sealing key magic constant\x00")
	serverSealKey := deriveKey(exportedSessionKey[:],
		"session key to server-to-client sealing key magic constant\x00")

	s.clientSeal, _ = rc4.NewCipher(clientSealKey[:]) //nolint:gosec // G405: MS-NLMP seals messages with RC4
	s.serverSeal, _ = rc4.NewCipher(serverSealKey[:]) //nolint:gosec // G405: MS-NLMP seals messages with RC4
	return s
}

// seal encrypts a message and produces signature(16) || ciphertext.
// Per MS-NLMP 3.4.4, the message is encrypted first, then the MAC is
// computed. Both operations share the same RC4 handle, so order affects
// keystream offsets.
func (s *ntlmSeal) seal(plaintext []byte) []byte {
	// Encrypt first (consumes len(plaintext) bytes of RC4 keystream)
	ciphertext := make([]byte, len(plaintext))
	s.clientSeal.XORKeyStream(ciphertext, plaintext)

	// MAC over plaintext (consumes 8 bytes of RC4 keystream for checksum encryption)
	sig := s.mac(s.clientSignKey[:], s.clientSeal, s.seqNumClient, plaintext)
	s.seqNumClient++

	s.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLM seal", slog.Int("plainLen", len(plaintext)), slog.Int("seqNum", int(s.seqNumClient)))
	return append(sig[:], ciphertext...)
}

// unseal decrypts a message and verifies the server's MAC.
// Input: signature(16) || ciphertext.
func (s *ntlmSeal) unseal(data []byte) ([]byte, error) {
	if len(data) < 16 {
		return nil, errors.New("ntlm seal: data too short")
	}
	sig := data[:16]
	ciphertext := data[16:]

	// Decrypt
	plaintext := make([]byte, len(ciphertext))
	s.serverSeal.XORKeyStream(plaintext, ciphertext)

	// Verify MAC
	expected := s.mac(s.serverSignKey[:], s.serverSeal, s.seqNumServer, plaintext)
	s.seqNumServer++

	if !hmac.Equal(sig, expected[:]) {
		return nil, errors.New("ntlm seal: MAC verification failed")
	}
	s.log.LogAttrs(context.Background(), slog.LevelDebug, "NTLM unseal", slog.Int("cipherLen", len(ciphertext)), slog.Int("seqNum", int(s.seqNumServer)))
	return plaintext, nil
}

// mac computes the NTLM MAC with Extended Session Security per MS-NLMP 3.4.4.2.
func (s *ntlmSeal) mac(signingKey []byte, sealHandle *rc4.Cipher, seqNum uint32, message []byte) [16]byte {
	var seqBuf [4]byte
	binary.LittleEndian.PutUint32(seqBuf[:], seqNum)

	// HMAC_MD5(SigningKey, SeqNum || Message)
	h := hmac.New(md5.New, signingKey)
	h.Write(seqBuf[:])
	h.Write(message)
	hmacResult := h.Sum(nil)

	// Truncate to first 8 bytes and encrypt with seal handle
	var encrypted [8]byte
	sealHandle.XORKeyStream(encrypted[:], hmacResult[:8])

	// Build signature: Version(4) + Checksum(8) + SeqNum(4)
	var sig [16]byte
	binary.LittleEndian.PutUint32(sig[0:4], 0x00000001) // Version
	copy(sig[4:12], encrypted[:])
	copy(sig[12:16], seqBuf[:])
	return sig
}

// deriveKey derives a signing or sealing key, SIGNKEY or SEALKEY with
// Extended Session Security and 128-bit keys (MS-NLMP 3.4.5.2-3): the
// MD5 hash of the exported session key and the direction's magic text.
func deriveKey(exportedSessionKey []byte, magic string) [16]byte {
	h := md5.New() //nolint:gosec // G401: MS-NLMP derives SIGNKEY and SEALKEY with MD5
	h.Write(exportedSessionKey)
	h.Write([]byte(magic))
	var key [16]byte
	copy(key[:], h.Sum(nil))
	return key
}

// makeSignature computes an NTLM MAC over the message (no encryption)
// and increments the client sequence number.
// Used for mechListMIC in SPNEGO (RFC 4178 §5).
func (s *ntlmSeal) makeSignature(message []byte) [16]byte {
	sig := s.mac(s.clientSignKey[:], s.clientSeal, s.seqNumClient, message)
	s.seqNumClient++
	return sig
}

// verifyServerMechListMIC checks the mechListMIC from the server's final
// SPNEGO token: an NTLM signature over the mechanism list made with the
// server-to-client keys, sequence number 0 and a fresh RC4 handle, as the
// client made its own. The handle comes from a new seal, so the sealing
// state that unsealing pubKeyAuth relies on stays unchanged.
func (s *ntlmSeal) verifyServerMechListMIC(exportedSessionKey [16]byte, mechTypeList, mic []byte) error {
	fresh := newNTLMSeal(exportedSessionKey, s.log)
	want := s.mac(s.serverSignKey[:], fresh.serverSeal, 0, mechTypeList)
	if !hmac.Equal(mic, want[:]) {
		return errors.New("ntlm: server mechListMIC does not verify")
	}
	return nil
}

// resetCipherState reinitializes the RC4 cipher handles from the exported
// session key, without resetting sequence numbers.
// This matches the NTLM spec behavior: after mechListMIC computation,
// the cipher state is reset so that subsequent seal/unseal operations
// start with fresh RC4 keystreams.
func (s *ntlmSeal) resetCipherState(exportedSessionKey [16]byte) {
	clientSealKey := deriveKey(exportedSessionKey[:],
		"session key to client-to-server sealing key magic constant\x00")
	serverSealKey := deriveKey(exportedSessionKey[:],
		"session key to server-to-client sealing key magic constant\x00")
	s.clientSeal, _ = rc4.NewCipher(clientSealKey[:]) //nolint:gosec // G405: MS-NLMP seals messages with RC4
	s.serverSeal, _ = rc4.NewCipher(serverSealKey[:]) //nolint:gosec // G405: MS-NLMP seals messages with RC4
}
