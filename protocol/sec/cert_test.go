package sec

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Pre-generated keys and certs, initialized once in TestMain.
var (
	testKey1     *rsa.PrivateKey
	testKey2     *rsa.PrivateKey
	testCertDER1 []byte // self-signed cert using testKey1
	testCertDER2 []byte // self-signed cert using testKey2
)

// TestMain generates the RSA keys and certificates the tests share.
func TestMain(m *testing.M) {
	var err error
	testKey1, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic("generating test key 1: " + err.Error())
	}
	testKey2, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic("generating test key 2: " + err.Error())
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "RDP Test Server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	testCertDER1, err = x509.CreateCertificate(rand.Reader, template, template, &testKey1.PublicKey, testKey1)
	if err != nil {
		panic("creating test cert 1: " + err.Error())
	}
	template.SerialNumber = big.NewInt(2)
	testCertDER2, err = x509.CreateCertificate(rand.Reader, template, template, &testKey2.PublicKey, testKey2)
	if err != nil {
		panic("creating test cert 2: " + err.Error())
	}

	os.Exit(m.Run())
}

// buildProprietaryCert builds a minimal proprietary certificate with a
// 512-bit RSA key.
func buildProprietaryCert(modulus []byte, pubExp uint32) []byte {
	keyLen := len(modulus) // includes 8-byte zero padding
	pkBlobLen := 20 + keyLen

	// Signature blob: minimal (we skip validation)
	sigBlob := make([]byte, 72) // typical signature size

	certLen := 12 + 4 + pkBlobLen + 4 + len(sigBlob)
	cert := make([]byte, certLen)
	off := 0

	// dwVersion = 1 (proprietary)
	binary.LittleEndian.PutUint32(cert[off:], certVersionProp)
	off += 4
	// dwSigAlgId
	binary.LittleEndian.PutUint32(cert[off:], sigAlgRSA)
	off += 4
	// dwKeyAlgId
	binary.LittleEndian.PutUint32(cert[off:], keyAlgRSA)
	off += 4
	// wPublicKeyBlobType + wPublicKeyBlobLen
	binary.LittleEndian.PutUint16(cert[off:], publicKeyBlobType)
	binary.LittleEndian.PutUint16(cert[off+2:], uint16(pkBlobLen))
	off += 4

	// PublicKeyBlob
	binary.LittleEndian.PutUint32(cert[off:], rsaKeyMagic)
	binary.LittleEndian.PutUint32(cert[off+4:], uint32(keyLen))
	binary.LittleEndian.PutUint32(cert[off+8:], uint32((keyLen-8)*8)) // bitLen
	binary.LittleEndian.PutUint32(cert[off+12:], uint32(keyLen-9))    // datalen
	binary.LittleEndian.PutUint32(cert[off+16:], pubExp)
	copy(cert[off+20:], modulus)
	off += pkBlobLen

	// wSignatureBlobType + wSignatureBlobLen
	binary.LittleEndian.PutUint16(cert[off:], signatureBlobType)
	binary.LittleEndian.PutUint16(cert[off+2:], uint16(len(sigBlob)))
	off += 4
	copy(cert[off:], sigBlob)

	return cert
}

// buildServerSecurityBlob builds a complete RawData blob for testing.
func buildServerSecurityBlob(serverRandom []byte, certData []byte) []byte {
	buf := make([]byte, 8+len(serverRandom)+len(certData))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(serverRandom)))
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(certData)))
	copy(buf[8:], serverRandom)
	copy(buf[8+len(serverRandom):], certData)
	return buf
}

// buildX509CertChain builds an X.509 certificate chain blob for testing.
// certs is a list of DER-encoded certificates; the last is the terminal
// server certificate.
func buildX509CertChain(certs ...[]byte) []byte {
	// dwVersion(4) + numCerts(4) + for each: cbCert(4) + cert
	size := 8
	for _, c := range certs {
		size += 4 + len(c)
	}

	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf[0:4], certVersionX509)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(certs)))

	off := 8
	for _, c := range certs {
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(len(c)))
		off += 4
		copy(buf[off:], c)
		off += len(c)
	}
	return buf
}

// TestDecodeServerSecurityBlob_Valid512 reads the server random and a 512-bit
// proprietary key.
func TestDecodeServerSecurityBlob_Valid512(t *testing.T) {
	// 512-bit key: 64 bytes modulus + 8 bytes zero padding = 72 bytes
	modulus := make([]byte, 72)
	for i := range modulus[:64] {
		modulus[i] = byte(i + 1) // non-zero modulus bytes
	}
	// last 8 bytes are zero padding

	certData := buildProprietaryCert(modulus, 65537)
	serverRandom := make([]byte, 32)
	for i := range serverRandom {
		serverRandom[i] = byte(i)
	}

	rawData := buildServerSecurityBlob(serverRandom, certData)
	blob, err := DecodeServerSecurityBlob(rawData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(blob.ServerRandom) != 32 {
		t.Errorf("ServerRandom length = %d, want 32", len(blob.ServerRandom))
	}
	for i, b := range blob.ServerRandom {
		if b != byte(i) {
			t.Errorf("ServerRandom[%d] = %02X, want %02X", i, b, byte(i))
			break
		}
	}

	pk := blob.Certificate.PublicKey
	if pk.PubExp != 65537 {
		t.Errorf("PubExp = %d, want 65537", pk.PubExp)
	}
	if pk.BitLen != 512 {
		t.Errorf("BitLen = %d, want 512", pk.BitLen)
	}
	if len(pk.Modulus) != 72 {
		t.Errorf("Modulus length = %d, want 72", len(pk.Modulus))
	}
}

// TestDecodeServerSecurityBlob_ShortData refuses a blob shorter than its two
// length fields.
func TestDecodeServerSecurityBlob_ShortData(t *testing.T) {
	_, err := DecodeServerSecurityBlob([]byte{0x01, 0x02, 0x03})
	if err == nil {
		t.Fatal("expected error for short data")
	}
}

// TestDecodeServerSecurityBlob_TruncatedPayload refuses a blob whose lengths
// run past its data.
func TestDecodeServerSecurityBlob_TruncatedPayload(t *testing.T) {
	// serverRandomLen=32, serverCertLen=100, but only provide 40 total bytes
	buf := make([]byte, 40)
	binary.LittleEndian.PutUint32(buf[0:4], 32)
	binary.LittleEndian.PutUint32(buf[4:8], 100)
	_, err := DecodeServerSecurityBlob(buf)
	if err == nil {
		t.Fatal("expected error for truncated payload")
	}
}

// TestDecodeServerSecurityBlob_BadMagic refuses a key blob without the RSA1
// magic.
func TestDecodeServerSecurityBlob_BadMagic(t *testing.T) {
	modulus := make([]byte, 72)
	certData := buildProprietaryCert(modulus, 65537)
	// Corrupt the RSA magic
	// magic is at offset 12 (version) + 4 + 4 + 4 (blob header) = 16 in certData
	binary.LittleEndian.PutUint32(certData[16:], 0xDEADBEEF)

	rawData := buildServerSecurityBlob(make([]byte, 32), certData)
	_, err := DecodeServerSecurityBlob(rawData)
	if err == nil {
		t.Fatal("expected error for bad RSA magic")
	}
}

// TestDecodeServerSecurityBlob_UnsupportedVersion refuses a certificate
// version other than 1 or 2.
func TestDecodeServerSecurityBlob_UnsupportedVersion(t *testing.T) {
	// Version 3 doesn't exist — should error
	certData := make([]byte, 40)
	binary.LittleEndian.PutUint32(certData[0:4], 3)
	rawData := buildServerSecurityBlob(make([]byte, 32), certData)
	_, err := DecodeServerSecurityBlob(rawData)
	if err == nil {
		t.Fatal("expected error for unsupported version")
	}
}

// TestDecodeX509CertChain_SingleCert reads the key of a one-certificate chain.
func TestDecodeX509CertChain_SingleCert(t *testing.T) {
	certData := buildX509CertChain(testCertDER1)
	rawData := buildServerSecurityBlob(make([]byte, 32), certData)

	blob, err := DecodeServerSecurityBlob(rawData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	pk := blob.Certificate.PublicKey
	if pk.BitLen != 2048 {
		t.Errorf("BitLen = %d, want 2048", pk.BitLen)
	}
	if pk.PubExp != uint32(testKey1.E) {
		t.Errorf("PubExp = %d, want %d", pk.PubExp, testKey1.E)
	}

	// Verify modulus: should be little-endian + 8 zero bytes
	wantModBytes := testKey1.N.Bytes() // big-endian
	wantModLen := len(wantModBytes)
	if len(pk.Modulus) != wantModLen+8 {
		t.Fatalf("Modulus length = %d, want %d", len(pk.Modulus), wantModLen+8)
	}
	// Check LE reversal
	for i := range wantModLen {
		if pk.Modulus[i] != wantModBytes[wantModLen-1-i] {
			t.Errorf("Modulus[%d] = %02X, want %02X", i, pk.Modulus[i], wantModBytes[wantModLen-1-i])
			break
		}
	}
	// Check 8-byte zero padding
	for i := wantModLen; i < wantModLen+8; i++ {
		if pk.Modulus[i] != 0 {
			t.Errorf("Modulus padding[%d] = %02X, want 0", i, pk.Modulus[i])
		}
	}
}

// TestDecodeX509CertChain_MultipleCerts takes the key from the last
// certificate of a chain.
func TestDecodeX509CertChain_MultipleCerts(t *testing.T) {
	// Chain: key1 cert first (as "CA"), key2 cert last (terminal server)
	certData := buildX509CertChain(testCertDER1, testCertDER2)
	rawData := buildServerSecurityBlob(make([]byte, 32), certData)

	blob, err := DecodeServerSecurityBlob(rawData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should extract key2 (last cert), not key1
	pk := blob.Certificate.PublicKey
	if pk.PubExp != uint32(testKey2.E) {
		t.Errorf("got wrong key: PubExp = %d", pk.PubExp)
	}
	if pk.BitLen != uint32(testKey2.N.BitLen()) {
		t.Errorf("BitLen = %d, want %d", pk.BitLen, testKey2.N.BitLen())
	}
	// The keys share their exponent and size, so only the modulus tells
	// them apart: key 2's, little-endian, with 8 zero bytes.
	want := append(slices.Clone(testKey2.N.Bytes()), make([]byte, 8)...)
	slices.Reverse(want[:len(want)-8])
	if !bytes.Equal(pk.Modulus, want) {
		t.Error("modulus is not key 2's")
	}
}

// TestDecodeX509CertChain_NoCerts refuses a chain without certificates.
func TestDecodeX509CertChain_NoCerts(t *testing.T) {
	// numCerts = 0
	certData := make([]byte, 8)
	binary.LittleEndian.PutUint32(certData[0:4], certVersionX509)
	binary.LittleEndian.PutUint32(certData[4:8], 0)

	rawData := buildServerSecurityBlob(make([]byte, 32), certData)
	_, err := DecodeServerSecurityBlob(rawData)
	if err == nil {
		t.Fatal("expected error for zero certificates")
	}
}

// TestDecodeX509CertChain_TruncatedBlob refuses a certificate that runs past
// the chain.
func TestDecodeX509CertChain_TruncatedBlob(t *testing.T) {
	// Claim 1 cert of 500 bytes but only provide 10
	certData := make([]byte, 22) // 4+4+4+10
	binary.LittleEndian.PutUint32(certData[0:4], certVersionX509)
	binary.LittleEndian.PutUint32(certData[4:8], 1)
	binary.LittleEndian.PutUint32(certData[8:12], 500) // cbCert = 500

	rawData := buildServerSecurityBlob(make([]byte, 32), certData)
	_, err := DecodeServerSecurityBlob(rawData)
	if err == nil {
		t.Fatal("expected error for truncated cert blob")
	}
}

// TestDecodeX509CertChain_InvalidDER refuses a certificate that is not DER.
func TestDecodeX509CertChain_InvalidDER(t *testing.T) {
	// Valid structure but garbage DER data
	garbage := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x00, 0x01, 0x02, 0x03}
	certData := buildX509CertChain(garbage)
	rawData := buildServerSecurityBlob(make([]byte, 32), certData)

	_, err := DecodeServerSecurityBlob(rawData)
	if err == nil {
		t.Fatal("expected error for invalid DER")
	}
}

// TestDecodeX509CertChain_RSAEncryptRoundtrip encrypts with a chain's key so
// that the private key decrypts it.
func TestDecodeX509CertChain_RSAEncryptRoundtrip(t *testing.T) {
	certData := buildX509CertChain(testCertDER1)
	rawData := buildServerSecurityBlob(make([]byte, 32), certData)

	blob, err := DecodeServerSecurityBlob(rawData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Encrypt a 32-byte client random
	clientRandom := make([]byte, 32)
	for i := range clientRandom {
		clientRandom[i] = byte(i)
	}
	encrypted := RSAEncrypt(clientRandom, &blob.Certificate.PublicKey)
	if len(encrypted) == 0 {
		t.Fatal("RSAEncrypt returned empty result")
	}

	// Verify the ciphertext length: BitLen/8 + 8 zero bytes
	expectedLen := int(blob.Certificate.PublicKey.BitLen/8) + 8
	if len(encrypted) != expectedLen {
		t.Errorf("encrypted length = %d, want %d", len(encrypted), expectedLen)
	}
}

// rsaKeyBlob builds an RSA1 public key blob with the given modulus
// length field, bit length and modulus bytes.
func rsaKeyBlob(keyLen, bitLen uint32, modulus []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 0x31415352)
	b = binary.LittleEndian.AppendUint32(b, keyLen)
	b = binary.LittleEndian.AppendUint32(b, bitLen)
	b = binary.LittleEndian.AppendUint32(b, bitLen/8-1)
	b = binary.LittleEndian.AppendUint32(b, 65537)
	return append(b, modulus...)
}

// proprietaryCertWith wraps a key blob in a proprietary certificate.
func proprietaryCertWith(keyBlob []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 1)
	b = binary.LittleEndian.AppendUint32(b, 1)
	b = binary.LittleEndian.AppendUint32(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 6)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(keyBlob)))
	return append(b, keyBlob...)
}

// decodeWithoutPanic decodes a certificate and reports a panic as an
// error.
func decodeWithoutPanic(data []byte) (cert *ServerCertificate, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			cert = nil
		}
	}()
	return DecodeServerCertificate(data)
}

// TestDecodeRSAPublicKeyBlobLimits refuses a modulus length past the
// blob, including one whose sum with the header wraps 32 bits, and a bit
// length longer than the modulus, which RSAEncrypt would allocate.
func TestDecodeRSAPublicKeyBlobLimits(t *testing.T) {
	modulus := make([]byte, 72)
	modulus[63] = 0x80
	for name, blob := range map[string][]byte{
		"wrapping key length":      rsaKeyBlob(0xFFFFFFF0, 512, modulus),
		"key length past the data": rsaKeyBlob(73, 512, modulus),
		"bit length past modulus":  rsaKeyBlob(72, 4096, modulus),
		"bit length of 2^32-8":     rsaKeyBlob(72, 0xFFFFFFF8, modulus),
		"zero bit length":          rsaKeyBlob(72, 0, modulus),
		"zero modulus":             rsaKeyBlob(72, 512, make([]byte, 72)),
	} {
		if cert, err := decodeWithoutPanic(proprietaryCertWith(blob)); err == nil || strings.HasPrefix(err.Error(), "panic") {
			t.Errorf("%s: %+v, %v", name, cert, err)
		}
	}
	cert, err := decodeWithoutPanic(proprietaryCertWith(rsaKeyBlob(72, 512, modulus)))
	if err != nil || cert.PublicKey.BitLen != 512 || len(cert.PublicKey.Modulus) != 72 {
		t.Fatalf("valid blob: %+v, %v", cert, err)
	} // A bit length that fills the modulus exactly is accepted.
	cert, err = decodeWithoutPanic(proprietaryCertWith(rsaKeyBlob(64, 512, modulus[:64])))
	if err != nil || cert.PublicKey.BitLen != 512 {
		t.Fatalf("bit length filling the modulus: %+v, %v", cert, err)
	}
}

// TestDecodeX509CertChainHugeLength refuses a certificate length of
// 2^31 or more, which a 32-bit int turns negative.
func TestDecodeX509CertChainHugeLength(t *testing.T) {
	for _, size := range []uint32{0x80000000, 0xFFFFFFFF} {
		chain := binary.LittleEndian.AppendUint32(nil, 2)
		chain = binary.LittleEndian.AppendUint32(chain, 1)
		chain = binary.LittleEndian.AppendUint32(chain, size)
		chain = append(chain, 1, 2, 3, 4)
		if cert, err := decodeWithoutPanic(chain); err == nil || strings.HasPrefix(err.Error(), "panic") {
			t.Errorf("length %#x: %+v, %v", size, cert, err)
		}
	}
}

// fallbackCert builds a DER certificate that crypto/x509 rejects but
// whose sixth TBSCertificate field is an RSA SubjectPublicKeyInfo with
// the given modulus and exponent.
func fallbackCert(t *testing.T, n *big.Int, e int64) []byte {
	t.Helper()
	key, err := asn1.Marshal(struct {
		N *big.Int
		E int64
	}{n, e})
	if err != nil {
		t.Fatal(err)
	}
	spki, err := asn1.Marshal(struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}}, asn1.BitString{Bytes: key, BitLength: 8 * len(key)}})
	if err != nil {
		t.Fatal(err)
	}
	tbs := make([]byte, 0, 18+len(spki))
	for range 6 {
		tbs = append(tbs, 0x02, 0x01, 0x00) // six INTEGER 0 placeholders
	}
	tbs = append(tbs, spki...)
	inner, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: tbs})
	outer, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: inner})
	return outer
}

// TestDecodeX509FallbackKeyRange accepts a key that only the raw ASN.1
// walk can read, and refuses one whose exponent does not fit 32 bits or
// is not positive, or whose modulus is not positive.
func TestDecodeX509FallbackKeyRange(t *testing.T) {
	n := new(big.Int).Lsh(big.NewInt(1), 511)
	n.Add(n, big.NewInt(1))
	chain := func(der []byte) []byte {
		b := binary.LittleEndian.AppendUint32(nil, 2)
		b = binary.LittleEndian.AppendUint32(b, 1)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(der)))
		return append(b, der...)
	}
	cert, err := decodeWithoutPanic(chain(fallbackCert(t, n, 65537)))
	if err != nil || cert.PublicKey.PubExp != 65537 || cert.PublicKey.BitLen != 512 {
		t.Fatalf("fallback key: %+v, %v", cert, err)
	}
	if cert, err := decodeWithoutPanic(chain(fallbackCert(t, n, 1<<32-1))); err != nil || cert.PublicKey.PubExp != 1<<32-1 {
		t.Fatalf("largest 32-bit exponent: %v", err)
	}
	largest := new(big.Int).Lsh(big.NewInt(1), 16383)
	if cert, err := decodeWithoutPanic(chain(fallbackCert(t, largest, 3))); err != nil || cert.PublicKey.BitLen != 16384 {
		t.Fatalf("16384-bit key: %v", err)
	}
	for name, der := range map[string][]byte{
		"exponent past 32 bits":   fallbackCert(t, n, 1<<32),
		"negative exponent":       fallbackCert(t, n, -3),
		"zero exponent":           fallbackCert(t, n, 0),
		"negative modulus":        fallbackCert(t, new(big.Int).Neg(n), 65537),
		"zero modulus":            fallbackCert(t, big.NewInt(0), 65537),
		"modulus past 16384 bits": fallbackCert(t, new(big.Int).Lsh(big.NewInt(1), 16384), 65537),
	} {
		if cert, err := decodeWithoutPanic(chain(der)); err == nil || strings.HasPrefix(err.Error(), "panic") {
			t.Errorf("%s: %+v, %v", name, cert, err)
		}
	}
}

// TestDecodeServerSecurityBlobRandomLength refuses a server random that
// is not the 32 bytes MS-RDPBCGR specifies.
func TestDecodeServerSecurityBlobRandomLength(t *testing.T) {
	modulus := make([]byte, 72)
	modulus[63] = 0x80
	cert := proprietaryCertWith(rsaKeyBlob(72, 512, modulus))
	blob := func(random int) []byte {
		b := binary.LittleEndian.AppendUint32(nil, uint32(random))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(cert)))
		return slices.Concat(b, make([]byte, random), cert)
	}
	for _, n := range []int{0, 16, 31, 33} {
		if _, err := DecodeServerSecurityBlob(blob(n)); err == nil {
			t.Errorf("accepted a %d-byte server random", n)
		}
	}
	if got, err := DecodeServerSecurityBlob(blob(32)); err != nil || len(got.ServerRandom) != 32 {
		t.Errorf("32-byte server random: %v", err)
	}
}
