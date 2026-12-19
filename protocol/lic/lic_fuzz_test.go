package lic

import (
	"bytes"
	"slices"
	"testing"
)

// FuzzDecodeLicensing feeds arbitrary bytes to the decoders the client
// runs on the server's licensing messages. None may panic or exhaust
// memory, a decoded license request may not hold more bytes than it
// came from, and a decoded blob must encode to the bytes it was read
// from.
func FuzzDecodeLicensing(f *testing.F) {
	f.Add(newParts().encode())
	f.Add(buildSyntheticLicenseRequest())
	f.Add(slices.Concat(u32(1), blobBytes(BBEncryptedBlob, []byte("challenge")), make([]byte, 16)))
	f.Add(slices.Concat(u32(StatusValidClient), u32(STNoTransition), blobBytes(BBErrorBlob, nil)))
	f.Fuzz(func(t *testing.T, data []byte) {
		if lr, err := DecodeLicenseRequest(data); err == nil {
			checkLicenseRequest(t, lr, len(data))
		}
		if pc, err := DecodePlatformChallenge(data); err == nil &&
			8+len(pc.EncryptedChallenge.Data)+len(pc.MACData) > len(data) {
			t.Fatalf("challenge of %d bytes decoded from %d", len(pc.EncryptedChallenge.Data), len(data))
		}
		_, _ = DecodeErrorAlert(data)
		if b, rest, err := DecodeBlob(data); err == nil {
			encoded, err := EncodeBlob(b)
			if err != nil || !bytes.Equal(encoded, data[:len(data)-len(rest)]) {
				t.Fatalf("blob %x encoded as %x, %v", data[:len(data)-len(rest)], encoded, err)
			}
		}
	})
}

// checkLicenseRequest fails t if lr's parts and their length fields
// need more than the n bytes it was decoded from.
func checkLicenseRequest(t *testing.T, lr *LicenseRequestData, n int) {
	t.Helper()
	info := lr.ProductInfo
	if int64(info.CompanyLen) != int64(len(info.Company)) || int64(info.ProductLen) != int64(len(info.Product)) {
		t.Fatalf("company %d of %d bytes, product %d of %d", len(info.Company), info.CompanyLen,
			len(info.Product), info.ProductLen)
	}
	used := 32 + 12 + len(info.Company) + len(info.Product) + 8 + len(lr.KeyExchangeList.Data) + len(lr.ServerCert) + 4
	for _, scope := range lr.ScopeList {
		used += 4 + len(scope.Data)
	}
	if used > n {
		t.Fatalf("decoded %d bytes from %d", used, n)
	}
}
