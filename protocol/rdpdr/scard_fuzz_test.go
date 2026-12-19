package rdpdr

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"
)

// FuzzScardIOCTL sends one arbitrary call to a smart card device whose
// backend succeeds with data for every call. The device must answer it
// exactly once without a panic, and a failed call's reply must hold
// only zeros after its ReturnCode (MS-RDPESC 2.2.3).
func FuzzScardIOCTL(f *testing.F) {
	codes := make([]uint32, 0, 1+len(scardOps))
	codes = append(codes, scardIOCTLGetReaderIcon)
	for code := range scardOps {
		codes = append(codes, code)
	}
	slices.Sort(codes)
	for _, c := range scardCalls {
		f.Add(uint8(slices.Index(codes, c.ioctl)), []byte(c.body))
	}
	f.Add(uint8(slices.Index(codes, scardIOCTLTransmit)), []byte(ndrStream{}.handleInline().
		u32(ScardProtocolT1, 3, refC, 5, refD, refB, 0, 0xFFFFFFFF).handleDeferred().
		conformant([]byte{1, 2, 3}).conformant([]byte{0, 0xA4, 4, 0, 0}).u32(2, 2, refC).conformant([]byte{1, 2})))
	f.Fuzz(func(t *testing.T, pick uint8, body []byte) {
		s := newScardHarness(t, &scardRecorder{
			readers: []byte("R1\x00R2\x00\x00"),
			states:  []ScardReaderState{{Reader: "R1", EventState: ScardStatePresent, ATR: []byte{0x3B, 0}}},
			status:  ScardReaderState{Reader: "R1", ATR: []byte{0x3B, 0}},
			recvPCI: make([]byte, 8),
			recv:    []byte{0x90, 0x00},
			out:     []byte{1, 2, 3},
		})
		got := s.call(codes[int(pick)%len(codes)], body)
		if len(got) < 4 {
			t.Fatalf("reply %x has no ReturnCode", got)
		}
		if rc := binary.LittleEndian.Uint32(got); rc != ScardSuccess && slices.ContainsFunc(got[4:], func(b byte) bool { return b != 0 }) {
			t.Fatalf("failed reply 0x%08X carries data: %x", rc, got)
		}
		select {
		case pdu := <-s.sent:
			t.Fatalf("second completion %x", pdu)
		case <-time.After(time.Millisecond):
		}
	})
}
