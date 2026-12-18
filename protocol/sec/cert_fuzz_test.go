package sec

import (
	"math/big"
	"testing"
)

// FuzzDecodeServerCertificate decodes arbitrary server certificates. A
// certificate that decodes must give a key whose bit length fits its
// modulus, so that RSAEncrypt returns BitLen/8 bytes plus the 8 zero
// bytes without panicking or allocating more than the input holds.
func FuzzDecodeServerCertificate(f *testing.F) {
	modulus := make([]byte, 72)
	modulus[63] = 0x80
	modulus[0] = 0x01
	f.Add(proprietaryCertWith(rsaKeyBlob(72, 512, modulus)))
	f.Add(proprietaryCertWith(rsaKeyBlob(0xFFFFFFF0, 512, modulus)))
	f.Add(buildX509CertChain(testCertDER1))
	f.Add(buildX509CertChain(testCertDER1, testCertDER2))
	n := new(big.Int).Lsh(big.NewInt(1), 511)
	f.Add(buildX509CertChain(fallbackCert(&testing.T{}, n.Add(n, big.NewInt(1)), 65537)))
	f.Fuzz(func(t *testing.T, data []byte) {
		cert, err := DecodeServerCertificate(data)
		if err != nil {
			return
		}
		key := cert.PublicKey
		if key.BitLen == 0 || int(key.BitLen/8) > len(key.Modulus) || len(key.Modulus) > len(data) {
			t.Fatalf("key of %d bits with a %d-byte modulus from %d bytes", key.BitLen, len(key.Modulus), len(data))
		}
		random := make([]byte, 32)
		random[0] = 7
		if out := RSAEncrypt(random, &key); len(out) != int(key.BitLen/8)+8 {
			t.Fatalf("RSAEncrypt gave %d bytes for a %d-bit key", len(out), key.BitLen)
		}
	})
}
