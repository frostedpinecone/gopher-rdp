package urbdrc

import (
	"encoding/binary"
	"slices"
	"testing"
)

// limitDevice answers like urbDevice and fails the test when it is
// asked to move more than the client's limits allow.
type limitDevice struct {
	urbDevice
	t *testing.T
}

// ControlTransfer checks the buffer against the 16-bit wLength.
func (d *limitDevice) ControlTransfer(bm, req uint8, value, index uint16, data []byte, timeout uint32) (int, uint32) {
	if len(data) > maxControlTransfer {
		d.t.Errorf("control transfer of %d bytes", len(data))
	}
	return d.urbDevice.ControlTransfer(bm, req, value, index, data, timeout)
}

// BulkOrInterruptTransfer checks the buffer against the advertised
// MaximumTransferSize.
func (d *limitDevice) BulkOrInterruptTransfer(ep uint8, data []byte, timeout uint32) (int, uint32) {
	if len(data) > maxBulkTransfer {
		d.t.Errorf("bulk transfer of %d bytes", len(data))
	}
	return d.urbDevice.BulkOrInterruptTransfer(ep, data, timeout)
}

// IsochTransfer checks the packet count and answers every packet.
func (d *limitDevice) IsochTransfer(_ uint8, _, _ uint32, packets []IsochPacket, _ []byte, _ uint32) ([]IsochPacketResult, []byte, uint32) {
	if len(packets) > maxIsochPackets {
		d.t.Errorf("isochronous transfer of %d packets", len(packets))
	}
	results := make([]IsochPacketResult, len(packets))
	for i, p := range packets {
		results[i] = IsochPacketResult{Offset: p.Offset, Status: 0xC0000E00}
	}
	return results, nil, 0xC0000E00
}

// checkCompletion fails t unless msg is a URB_COMPLETION or
// URB_COMPLETION_NO_DATA for the test request whose lengths add up.
func checkCompletion(t *testing.T, msg []byte) {
	t.Helper()
	if len(msg) < 36 {
		t.Fatalf("completion of %d bytes: %x", len(msg), msg)
	}
	le := binary.LittleEndian
	fn, cb := le.Uint32(msg[8:12]), le.Uint32(msg[16:20])
	if le.Uint32(msg[0:4]) != 0x40000000|testReqCompletion || le.Uint32(msg[4:8]) != testMessageID ||
		(fn != 0x101 && fn != 0x102) || cb < 8 || uint32(le.Uint16(msg[20:22])) != cb || int64(cb)+28 > int64(len(msg)) {
		t.Fatalf("completion header %x", msg)
	}
	outputSize := le.Uint32(msg[20+cb+4:])
	if int64(len(msg)) != 28+int64(cb)+int64(outputSize) || (fn == 0x101) != (outputSize > 0) {
		t.Fatalf("completion with function %#x, result %d and output %d bytes in %d: %x", fn, cb, outputSize, len(msg), msg)
	}
}

// FuzzTransferRequest feeds arbitrary transfer requests to the handler.
// None may panic, ask the device for more than the limits allow, or
// produce a completion whose lengths do not add up.
func FuzzTransferRequest(f *testing.F) {
	setup := []byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 0x12, 0x00}
	f.Add(transferBody(0x0008, testRequestID, slices.Concat(le32b(0), le32b(1), setup), 18, nil), true)
	f.Add(transferBody(0x0009, testRequestID, slices.Concat(le32b(0x02), le32b(0)), 3, []byte{1, 2, 3}), false)
	f.Add(transferBody(0x000A, testRequestID, isochFields(2), 384, nil), true)
	f.Add(transferBody(0x0000, testRequestID, selectConfigurationFields(), 0, nil), true)
	f.Add(transferBody(0x0001, testRequestID, slices.Concat(le32b(0), le16b(12), le16b(0), []byte{1, 2}, le16b(0), le32b(0)), 0, nil), true)
	f.Add(transferBody(0x0017, testRequestID, slices.Concat(le32b(0), []byte{0, 0x42}, le16b(1), le16b(1), le16b(0)), 1, []byte{9}), false)
	f.Fuzz(func(t *testing.T, body []byte, in bool) {
		dev := &limitDevice{urbDevice: urbDevice{reply: replyData}, t: t}
		for _, msg := range runTransfer(t, dev, in, body) {
			checkCompletion(t, msg)
		}
	})
}

// FuzzReadMSUSBConfig feeds arbitrary interface lists to the
// configuration reader. It may not panic or read past the data, must
// return the interfaces and pipes it was told of, and a configuration
// that fits its result must be written at exactly its computed size.
func FuzzReadMSUSBConfig(f *testing.F) {
	f.Add(selectConfigurationFields()[8:], uint32(1))
	f.Add(slices.Concat(le16b(36), le16b(2), []byte{0, 0, 0, 0}, le32b(2), make([]byte, 24), []byte{9, 2, 0x20, 0, 1, 1}), uint32(1))
	f.Add([]byte{9, 2, 0x20, 0, 1, 1}, uint32(0))
	f.Fuzz(func(t *testing.T, data []byte, numInterfaces uint32) {
		cfg, n := ReadMSUSBConfig(data, numInterfaces)
		if cfg == nil {
			if n != 0 {
				t.Fatalf("refused with %d bytes used", n)
			}
			return
		}
		if n < 6 || n > len(data) || uint64(len(cfg.Interfaces)) != uint64(numInterfaces) {
			t.Fatalf("used %d of %d bytes for %d of %d interfaces", n, len(data), len(cfg.Interfaces), numInterfaces)
		}
		for _, iface := range cfg.Interfaces {
			if iface.NumberOfPipes > maxPipes || uint64(len(iface.Pipes)) != uint64(iface.NumberOfPipes) {
				t.Fatalf("interface with %d pipes, %d read", iface.NumberOfPipes, len(iface.Pipes))
			}
		}
		if configFits(cfg) {
			if out := WriteMSUSBConfig(cfg); len(out) != configResultSize(cfg) {
				t.Fatalf("wrote %d bytes, computed %d", len(out), configResultSize(cfg))
			}
		}
	})
}
