package nla

import (
	"encoding/binary"
	"math/bits"
	"slices"
)

// md4Order lists, for each of MD4's three rounds, the message word that
// each of its 16 steps adds (RFC 1320 3.4).
var md4Order = [3][16]int{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{0, 4, 8, 12, 1, 5, 9, 13, 2, 6, 10, 14, 3, 7, 11, 15},
	{0, 8, 4, 12, 2, 10, 6, 14, 1, 9, 5, 13, 3, 11, 7, 15},
}

// md4Shifts lists each round's rotations, which repeat every four steps.
var md4Shifts = [3][4]int{{3, 7, 11, 19}, {3, 5, 9, 13}, {3, 9, 11, 15}}

// md4Sum computes the MD4 hash of data per RFC 1320.
// MD4 is required for NTLM password hashing (NT hash = MD4(UTF16LE(password))).
// Not available in Go's standard library.
func md4Sum(data []byte) [16]byte {
	// Pad to 56 bytes past a block boundary with 0x80 and zeros, then
	// add the message length in bits. The copy leaves data untouched.
	padded := (len(data)+8)/64*64 + 64
	msg := make([]byte, len(data), padded)
	copy(msg, data)
	msg = append(msg, 0x80)
	msg = append(msg, make([]byte, padded-8-len(msg))...)
	msg = binary.LittleEndian.AppendUint64(msg, uint64(len(data))*8)

	state := [4]uint32{0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476}
	for block := range slices.Chunk(msg, 64) {
		md4Block(&state, block)
	}
	var digest [16]byte
	for i, v := range state {
		binary.LittleEndian.PutUint32(digest[i*4:], v)
	}
	return digest
}

// md4Block adds one 64-byte block to the hash state. Each step updates
// one state word; renaming the words after every step lets one
// expression serve all of them.
func md4Block(state *[4]uint32, block []byte) {
	var x [16]uint32
	for i := range x {
		x[i] = binary.LittleEndian.Uint32(block[i*4:])
	}
	a, b, c, d := state[0], state[1], state[2], state[3]
	for round, order := range md4Order {
		for step, word := range order {
			var f uint32
			switch round {
			case 0:
				f = b&c | ^b&d
			case 1:
				f = (b&c | b&d | c&d) + 0x5A827999
			default:
				f = (b ^ c ^ d) + 0x6ED9EBA1
			}
			a = bits.RotateLeft32(a+f+x[word], md4Shifts[round][step%4])
			a, b, c, d = d, a, b, c
		}
	}
	state[0] += a
	state[1] += b
	state[2] += c
	state[3] += d
}
