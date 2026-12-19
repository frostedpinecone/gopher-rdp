package lic

import (
	"crypto/md5"  //nolint:gosec // G501: MS-RDPELE 5.1.2 and 5.1.5 derive licensing keys and MACs with MD5
	"crypto/rc4"  //nolint:gosec // G503: MS-RDPELE 5.1.3 encrypts licensing data with RC4
	"crypto/sha1" //nolint:gosec // G505: MS-RDPELE 5.1.2 and 5.1.5 derive licensing keys and MACs with SHA-1
	"encoding/binary"
	"fmt"
	"math"
)

// LicenseCrypto holds the licensing keys (MS-RDPELE 5.1.2) and computes
// MACs (5.1.5) and RC4 encryption (5.1.3, 5.1.4) with them.
type LicenseCrypto struct {
	MACSaltKey          []byte // 16 bytes
	LicensingEncryptKey []byte // 16 bytes
}

// DeriveLicenseKeys derives the licensing MAC salt key and encryption key
// from preMasterSecret, clientRandom, and serverRandom per MS-RDPELE 5.1.2.
//
// MasterSecret = SaltedHash("A") + SaltedHash("BB") + SaltedHash("CCC")
//
//	where SaltedHash(I) = MD5(PM + SHA1(I + PM + CR + SR))
//
// SessionKeyBlob = SaltedHash("A") + SaltedHash("BB") + SaltedHash("CCC")
//
//	where SaltedHash(I) = MD5(MS + SHA1(I + MS + SR + CR))  ← note reversed order
//
// MACSaltKey = SessionKeyBlob[0:16]
// LicensingEncryptionKey = FinalHash(SessionKeyBlob[16:32])
//
//	where FinalHash(K) = MD5(K + CR + SR)
func DeriveLicenseKeys(preMasterSecret, clientRandom, serverRandom []byte) *LicenseCrypto {
	// MasterSecret: uses clientRandom, serverRandom order
	masterSecret := make([]byte, 0, 48)
	masterSecret = append(masterSecret, saltedHash(preMasterSecret, []byte("A"), clientRandom, serverRandom)...)
	masterSecret = append(masterSecret, saltedHash(preMasterSecret, []byte("BB"), clientRandom, serverRandom)...)
	masterSecret = append(masterSecret, saltedHash(preMasterSecret, []byte("CCC"), clientRandom, serverRandom)...)

	// SessionKeyBlob: uses serverRandom, clientRandom order (reversed!)
	sessionKeyBlob := make([]byte, 0, 48)
	sessionKeyBlob = append(sessionKeyBlob, saltedHash(masterSecret, []byte("A"), serverRandom, clientRandom)...)
	sessionKeyBlob = append(sessionKeyBlob, saltedHash(masterSecret, []byte("BB"), serverRandom, clientRandom)...)
	sessionKeyBlob = append(sessionKeyBlob, saltedHash(masterSecret, []byte("CCC"), serverRandom, clientRandom)...)

	macSaltKey := make([]byte, 16)
	copy(macSaltKey, sessionKeyBlob[0:16])

	encKey := finalHash(sessionKeyBlob[16:32], clientRandom, serverRandom)

	return &LicenseCrypto{
		MACSaltKey:          macSaltKey,
		LicensingEncryptKey: encKey,
	}
}

// saltedHash computes SaltedHash(I) =
// MD5(secret + SHA1(I + secret + rand1 + rand2)).
func saltedHash(secret, iter, rand1, rand2 []byte) []byte {
	sha := sha1.New() //nolint:gosec // G401: MS-RDPELE 5.1.2 SaltedHash uses SHA-1
	sha.Write(iter)
	sha.Write(secret)
	sha.Write(rand1)
	sha.Write(rand2)
	shaHash := sha.Sum(nil)

	md := md5.New() //nolint:gosec // G401: MS-RDPELE 5.1.2 SaltedHash uses MD5
	md.Write(secret)
	md.Write(shaHash)
	return md.Sum(nil)
}

// finalHash computes FinalHash(K) = MD5(K + rand1 + rand2).
func finalHash(key, rand1, rand2 []byte) []byte {
	md := md5.New() //nolint:gosec // G401: MS-RDPELE 5.1.2 FinalHash uses MD5
	md.Write(key)
	md.Write(rand1)
	md.Write(rand2)
	return md.Sum(nil)
}

// MAC computes the licensing MAC per MS-RDPELE 5.1.5:
//
//	SHAResult = SHA1(MACSaltKey + Pad1 + LE32(len(data)) + data)
//	MAC = MD5(MACSaltKey + Pad2 + SHAResult)
//
// Returns 16-byte MAC.
func (lc *LicenseCrypto) MAC(data []byte) []byte {
	n := uint64(len(data))
	if n > math.MaxUint32 {
		// Licensing messages are at most 64 KiB.
		panic(fmt.Sprintf("lic: MAC over %d bytes", n))
	}
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(n))

	sha := sha1.New() //nolint:gosec // G401: the MS-RDPELE 5.1.5 MAC uses SHA-1
	sha.Write(lc.MACSaltKey)
	sha.Write(pad1[:])
	sha.Write(lenBuf[:])
	sha.Write(data)
	shaResult := sha.Sum(nil)

	md := md5.New() //nolint:gosec // G401: the MS-RDPELE 5.1.5 MAC uses MD5
	md.Write(lc.MACSaltKey)
	md.Write(pad2[:])
	md.Write(shaResult)
	return md.Sum(nil)
}

// Encrypt performs RC4 encryption with a fresh cipher per operation.
func (lc *LicenseCrypto) Encrypt(plaintext []byte) []byte {
	cipher, _ := rc4.NewCipher(lc.LicensingEncryptKey) //nolint:gosec // G405: MS-RDPELE 5.1.3 encrypts with RC4
	out := make([]byte, len(plaintext))
	cipher.XORKeyStream(out, plaintext)
	return out
}

// Decrypt performs RC4 decryption with a fresh cipher per operation.
// RC4 is symmetric, so this is the same as Encrypt.
func (lc *LicenseCrypto) Decrypt(ciphertext []byte) []byte {
	return lc.Encrypt(ciphertext)
}

// Pads for MAC computation (same as MS-RDPBCGR 5.3.6.1).
var (
	pad1 [40]byte
	pad2 [48]byte
)

// init fills the MAC pads.
func init() {
	for i := range pad1 {
		pad1[i] = 0x36
	}
	for i := range pad2 {
		pad2[i] = 0x5C
	}
}
