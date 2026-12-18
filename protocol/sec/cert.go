package sec

import (
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
)

// RSAPublicKey holds the server's RSA public key from a proprietary
// certificate.
type RSAPublicKey struct {
	BitLen  uint32
	PubExp  uint32
	Modulus []byte // little-endian, keylen bytes (includes 8-byte zero padding)
}

// ServerCertificate holds the extracted RSA public key from either a
// proprietary (version 1) or X.509 (version 2) server certificate.
type ServerCertificate struct {
	PublicKey RSAPublicKey
}

// ServerSecurityBlob holds the parsed server random and certificate from
// ServerSecurityData.RawData.
type ServerSecurityBlob struct {
	ServerRandom []byte // 32 bytes
	Certificate  ServerCertificate
}

// Certificate version and proprietary certificate constants.
const (
	certVersionMask   = 0x7FFFFFFF
	certVersionProp   = 1
	certVersionX509   = 2
	rsaKeyMagic       = 0x31415352 // "RSA1" little-endian
	sigAlgRSA         = 0x00000001
	keyAlgRSA         = 0x00000001
	publicKeyBlobType = 0x0006
	signatureBlobType = 0x0008
	// maxRSABits bounds an X.509 server key; RDP servers use 2048 bits or
	// fewer.
	maxRSABits = 16384
)

// DecodeServerSecurityBlob parses the RawData from ServerSecurityData
// into a ServerSecurityBlob containing the server random and proprietary
// certificate.
//
// RawData layout:
//
//	ServerRandomLen(u32) + ServerCertLen(u32) + ServerRandom(32) + ServerCertificate(variable)
func DecodeServerSecurityBlob(data []byte) (*ServerSecurityBlob, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("server security blob too short: %d bytes", len(data))
	}

	serverRandomLen := uint64(binary.LittleEndian.Uint32(data[0:4]))
	serverCertLen := uint64(binary.LittleEndian.Uint32(data[4:8]))

	if uint64(len(data)) < 8+serverRandomLen+serverCertLen {
		return nil, fmt.Errorf("server security blob truncated: need %d, have %d",
			8+serverRandomLen+serverCertLen, len(data))
	}
	if serverRandomLen != 32 {
		return nil, fmt.Errorf("server random of %d bytes, want 32", serverRandomLen)
	}

	blob := &ServerSecurityBlob{
		ServerRandom: make([]byte, serverRandomLen),
	}
	copy(blob.ServerRandom, data[8:8+serverRandomLen])

	certData := data[8+serverRandomLen : 8+serverRandomLen+serverCertLen]
	cert, err := DecodeServerCertificate(certData)
	if err != nil {
		return nil, err
	}
	blob.Certificate = *cert

	return blob, nil
}

// DecodeServerCertificate dispatches to proprietary (v1) or X.509 (v2) decoder
// based on dwVersion.
func DecodeServerCertificate(data []byte) (*ServerCertificate, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("server certificate too short: %d bytes", len(data))
	}

	dwVersion := binary.LittleEndian.Uint32(data[0:4])
	switch dwVersion & certVersionMask {
	case certVersionProp:
		return decodeProprietaryCert(data)
	case certVersionX509:
		return decodeX509CertChain(data)
	default:
		return nil, fmt.Errorf("unsupported certificate version %d", dwVersion&certVersionMask)
	}
}

// decodeProprietaryCert parses a proprietary certificate (version 1).
//
// Layout:
//
//	dwVersion(u32) + dwSigAlgId(u32) + dwKeyAlgId(u32) +
//	wPublicKeyBlobType(u16) + wPublicKeyBlobLen(u16) + PublicKeyBlob +
//	wSignatureBlobType(u16) + wSignatureBlobLen(u16) + SignatureBlob
func decodeProprietaryCert(data []byte) (*ServerCertificate, error) {
	if len(data) < 12 {
		return nil, fmt.Errorf("proprietary cert too short: %d bytes", len(data))
	}

	// Skip dwVersion(4) + dwSigAlgId(4) + dwKeyAlgId(4)
	off := 12

	// Public key blob
	if off+4 > len(data) {
		return nil, fmt.Errorf("proprietary cert truncated at public key blob header")
	}
	// wPublicKeyBlobType (u16) + wPublicKeyBlobLen (u16)
	pkBlobLen := int(binary.LittleEndian.Uint16(data[off+2 : off+4]))
	off += 4

	if off+pkBlobLen > len(data) {
		return nil, fmt.Errorf("proprietary cert truncated at public key blob data")
	}

	pubKey, err := decodeRSAPublicKeyBlob(data[off : off+pkBlobLen])
	if err != nil {
		return nil, err
	}

	// We skip signature validation (common practice for RDP clients).
	return &ServerCertificate{PublicKey: *pubKey}, nil
}

// decodeX509CertChain parses an X.509 certificate chain (version 2).
// The RSA public key is extracted from the last certificate in the chain
// (the terminal server certificate).
//
// Layout:
//
//	dwVersion(u32) + NumCertBlobs(u32) +
//	CertBlobArray[ cbCert(u32) + abCert(cbCert bytes) ... ]
func decodeX509CertChain(data []byte) (*ServerCertificate, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("X.509 cert chain too short: %d bytes", len(data))
	}

	numCerts := binary.LittleEndian.Uint32(data[4:8])
	if numCerts == 0 {
		return nil, fmt.Errorf("X.509 cert chain has no certificates")
	}

	// Walk through cert blobs, only parse the last one.
	off := 8
	var lastCertDER []byte
	for i := range numCerts {
		if off+4 > len(data) {
			return nil, fmt.Errorf("X.509 cert chain truncated at blob %d header", i)
		}
		cbCert := binary.LittleEndian.Uint32(data[off : off+4])
		off += 4
		// Compared in 64 bits: a 32-bit int would read 2^31 and more as
		// negative.
		if int64(cbCert) > int64(len(data)-off) {
			return nil, fmt.Errorf("X.509 cert chain truncated at blob %d data (need %d, have %d)",
				i, cbCert, len(data)-off)
		}
		end := off + int(cbCert)
		if i == numCerts-1 {
			lastCertDER = data[off:end]
		}
		off = end
	}

	// Parse the terminal server certificate. Try standard parsing first;
	// fall back to raw ASN.1 public key extraction if the certificate has
	// non-conforming extensions (e.g. authority key identifier marked critical).
	n, e, err := parseX509RSAPublicKey(lastCertDER)
	if err != nil {
		return nil, err
	}
	bits := n.BitLen()
	if n.Sign() < 0 || bits < 1 || bits > maxRSABits {
		return nil, fmt.Errorf("X.509 RSA modulus of %d bits is not positive or too large", bits)
	}
	if e < 1 || e > math.MaxUint32 {
		return nil, fmt.Errorf("X.509 RSA exponent %d does not fit 32 bits", e)
	}

	// Convert from crypto/rsa (big-endian big.Int) to RDP wire format
	// (little-endian modulus with 8-byte zero padding).
	modBytes := n.Bytes() // big-endian
	modLen := len(modBytes)

	// Reverse to little-endian + append 8 zero bytes.
	modulus := make([]byte, modLen+8)
	for i := range modLen {
		modulus[i] = modBytes[modLen-1-i]
	}

	return &ServerCertificate{
		PublicKey: RSAPublicKey{
			BitLen:  uint32(bits),
			PubExp:  uint32(e),
			Modulus: modulus,
		},
	}, nil
}

// decodeRSAPublicKeyBlob parses the RSA public key blob.
//
// Layout:
//
//	magic(u32) + keylen(u32) + bitlen(u32) + datalen(u32) + pubExp(u32) + modulus(keylen bytes)
func decodeRSAPublicKeyBlob(data []byte) (*RSAPublicKey, error) {
	if len(data) < 20 {
		return nil, fmt.Errorf("RSA public key blob too short: %d bytes", len(data))
	}

	magic := binary.LittleEndian.Uint32(data[0:4])
	if magic != rsaKeyMagic {
		return nil, fmt.Errorf("bad RSA public key magic: 0x%08X (expected 0x%08X)", magic, rsaKeyMagic)
	}

	keyLen := binary.LittleEndian.Uint32(data[4:8])
	bitLen := binary.LittleEndian.Uint32(data[8:12])
	// datalen at data[12:16] — not needed
	pubExp := binary.LittleEndian.Uint32(data[16:20])

	// Compared in 64 bits: 20+keyLen wraps in 32.
	if int64(keyLen) > int64(len(data)-20) {
		return nil, fmt.Errorf("RSA public key blob truncated: need %d modulus bytes, have %d",
			keyLen, len(data)-20)
	}
	// RSAEncrypt sizes its output from bitLen, so it must fit the modulus.
	if bitLen == 0 || bitLen/8 > keyLen {
		return nil, fmt.Errorf("RSA public key of %d bits does not fit its %d-byte modulus", bitLen, keyLen)
	}
	modulus := slices.Clone(data[20 : 20+int(keyLen)])
	// A zero modulus would make RSAEncrypt raise the client random to
	// the exponent without a modulus, which can exhaust memory.
	if !slices.ContainsFunc(modulus, func(b byte) bool { return b != 0 }) {
		return nil, errors.New("RSA public key has a zero modulus")
	}

	return &RSAPublicKey{
		BitLen:  bitLen,
		PubExp:  pubExp,
		Modulus: modulus,
	}, nil
}

// parseX509RSAPublicKey extracts the RSA public key from a DER-encoded
// X.509 certificate. It tries [x509.ParseCertificate] first and on
// failure falls back to raw ASN.1 SubjectPublicKeyInfo extraction, for
// certificates with non-conforming extensions that Go's parser rejects.
//
// The exponent is 64 bits wide, so that 32-bit builds read the same
// keys as 64-bit builds.
func parseX509RSAPublicKey(der []byte) (n *big.Int, e int64, err error) {
	cert, parseErr := x509.ParseCertificate(der)
	if parseErr == nil {
		rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			return nil, 0, fmt.Errorf("X.509 cert has non-RSA public key (%T)", cert.PublicKey)
		}
		return rsaPub.N, int64(rsaPub.E), nil
	}

	// Fallback: extract SubjectPublicKeyInfo directly from raw ASN.1.
	// Certificate ::= SEQUENCE { tbsCertificate TBSCertificate, ... }
	// TBSCertificate ::= SEQUENCE { version [0], serialNumber, signature,
	//                                issuer, validity, subject,
	//                                subjectPublicKeyInfo, ... }
	return extractRSAPublicKeyASN1(der, parseErr)
}

// extractRSAPublicKeyASN1 extracts an RSA public key from a DER
// certificate by walking the raw ASN.1 structure. origErr is the error
// of [x509.ParseCertificate], included in returned errors for context.
func extractRSAPublicKeyASN1(der []byte, origErr error) (*big.Int, int64, error) {
	var outer asn1.RawValue
	_, err := asn1.Unmarshal(der, &outer)
	if err != nil {
		return nil, 0, fmt.Errorf("X.509 fallback: outer SEQUENCE: %w (original: %w)", err, origErr)
	}

	// TBSCertificate is the first element of the Certificate SEQUENCE.
	var tbsRaw asn1.RawValue
	_, err = asn1.Unmarshal(outer.Bytes, &tbsRaw)
	if err != nil {
		return nil, 0, fmt.Errorf("X.509 fallback: TBSCertificate: %w (original: %w)", err, origErr)
	}

	// Walk 6 fields to reach subjectPublicKeyInfo (index 6).
	rest := tbsRaw.Bytes
	for i := range 6 {
		var field asn1.RawValue
		rest, err = asn1.Unmarshal(rest, &field)
		if err != nil {
			return nil, 0, fmt.Errorf("X.509 fallback: field %d: %w (original: %w)", i, err, origErr)
		}
	}

	// Parse SubjectPublicKeyInfo at current position.
	var pubKeyInfo struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err = asn1.Unmarshal(rest, &pubKeyInfo); err != nil {
		return nil, 0, fmt.Errorf("X.509 fallback: SubjectPublicKeyInfo: %w (original: %w)", err, origErr)
	}

	// Parse the RSA public key from the bit string payload.
	var rsaKey struct {
		N *big.Int
		E int64
	}
	if _, err = asn1.Unmarshal(pubKeyInfo.PublicKey.Bytes, &rsaKey); err != nil {
		return nil, 0, fmt.Errorf("X.509 fallback: RSA key: %w (original: %w)", err, origErr)
	}

	return rsaKey.N, rsaKey.E, nil
}
