package nla

import (
	"encoding/hex"
	"testing"
)

// TestMD4RFC1320Vectors checks the test suite of RFC 1320 A.5.
func TestMD4RFC1320Vectors(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", "31d6cfe0d16ae931b73c59d7e0c089c0"},
		{"a", "bde52cb31de33e46245e05fbdbd6fb24"},
		{"abc", "a448017aaf21d8525fc10ae87aa6729d"},
		{"message digest", "d9130a8164549fe818874806e1c7014b"},
		{"abcdefghijklmnopqrstuvwxyz", "d79e1c308aa5bbcdeea8ed63df412da9"},
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", "043f8582f241db351ce627e153e7f0e4"},
		{"12345678901234567890123456789012345678901234567890123456789012345678901234567890", "e33b4ddc9c38f2199c3e7b164fcc0536"},
	}

	for _, tt := range tests {
		got := md4Sum([]byte(tt.input))
		gotHex := hex.EncodeToString(got[:])
		if gotHex != tt.want {
			t.Errorf("md4(%q) = %s, want %s", tt.input, gotHex, tt.want)
		}
	}
}

// TestMD4NTHash checks the NT hash of "Password" against MS-NLMP.
func TestMD4NTHash(t *testing.T) {
	// NT hash = MD4(UTF16LE("Password"))
	// Known value from MS-NLMP spec and online NT hash calculators
	password := encodeUTF16LE("Password")
	got := md4Sum(password)
	want := "a4f49c406510bdcab6824ee7c30fd852"
	gotHex := hex.EncodeToString(got[:])
	if gotHex != want {
		t.Errorf("NT hash of 'Password' = %s, want %s", gotHex, want)
	}
}

// TestMD4PaddingBoundaries checks messages whose padding fills a block
// exactly, spills into a second one, or starts a third. The digests come
// from OpenSSL's legacy provider (openssl dgst -md4 -provider legacy).
func TestMD4PaddingBoundaries(t *testing.T) {
	for n, want := range map[int]string{
		55: "cc8a7f2bd608e3eeecb7f121d13bea55", 56: "b8e94b6408bbfa6ec9805bf21bc05cbd",
		63: "54ba4472fcd03e99cf28f90eed9f2ae0", 64: "2de6578f0e7898fa17acd84b79685d3a",
		65: "3a4f2ca37eebdf6dc99a6155517b74fc", 119: "9c1067170940ce8f8e4745d362675fab",
		120: "c5bb35660e3d0a286a96ea3aa4922b3c", 128: "e1275970eb67d2d996e6e658270aa149",
	} {
		data := make([]byte, n, n+64)
		for i := range data {
			data[i] = byte(i)
		}
		spare := data[:n+64]
		spare[n] = 0xaa
		if got := md4Sum(data); hex.EncodeToString(got[:]) != want || spare[n] != 0xaa {
			t.Errorf("md4Sum of %d bytes = %x, want %s; spare capacity %#x", n, got, want, spare[n])
		}
	}
}
