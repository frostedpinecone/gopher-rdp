package sec

import (
	"encoding/binary"
	"fmt"
	"math"
)

// EncodeSecurityExchange builds a Security Exchange PDU: a security
// header with SEC_EXCHANGE_PKT, the encrypted client random's length
// and the random. It refuses a random of 64 KiB or more, which could
// not travel in the one MCS packet that carries the PDU.
func EncodeSecurityExchange(encryptedClientRandom []byte) ([]byte, error) {
	n := len(encryptedClientRandom)
	if n > math.MaxUint16 {
		return nil, fmt.Errorf("sec: encrypted client random of %d bytes is too long", n)
	}
	buf := binary.LittleEndian.AppendUint16(nil, ExchangePkt)
	buf = binary.LittleEndian.AppendUint16(buf, 0) // flagsHi
	buf = binary.LittleEndian.AppendUint32(buf, uint32(n))
	return append(buf, encryptedClientRandom...), nil
}
