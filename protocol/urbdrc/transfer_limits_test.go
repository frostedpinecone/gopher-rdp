package urbdrc

import (
	"bytes"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
)

// invalidParameter is the completion that refuses the test request.
var invalidParameter = completion(0x80000300, nil, nil)

// TestTransferOutData checks that an OUT request gives the device its
// OutputBuffer and nothing else: the OutputBufferSize before it is not
// data (MS-RDPEUSB 2.2.6.8, and CbTsUrb in the example of 4.1.4).
func TestTransferOutData(t *testing.T) {
	success := completion(0, nil, nil)
	tests := []struct {
		name     string
		function uint16
		fields   []byte
		output   []byte
		want     string
	}{
		{"bulk", 0x0009, slices.Concat(le32b(0x00000002), le32b(0)), []byte{0xAA, 0xBB, 0xCC}, "bulk 02 out aabbcc 10000"},
		{"control", 0x0008, slices.Concat(le32b(0), le32b(0), []byte{0x21, 0x09, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00}),
			[]byte{1, 2, 3}, "control 21 09 0200 0000 out 010203 2000"},
		{"set feature", 0x000D, slices.Concat(le16b(1), le16b(0)), nil, "control 00 03 0001 0000 out  2000"},
		{"clear feature on an endpoint", 0x0012, slices.Concat(le16b(0), le16b(0x81)), nil, "control 02 01 0000 0081 out  2000"},
		{"set descriptor", 0x000C, slices.Concat([]byte{0, 0x22}, le16b(0)), []byte{0xAB, 0xCD}, "control 00 07 2200 0000 out abcd 2000"},
		{"vendor", 0x0017, slices.Concat(le32b(0), []byte{0, 0x42}, le16b(0x1234), le16b(1), le16b(0)),
			[]byte{9}, "control 40 42 1234 0001 out 09 2000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &urbDevice{}
			body := transferBody(tt.function, testRequestID, tt.fields, uint32(len(tt.output)), tt.output)
			sent := runTransfer(t, dev, false, body)
			if calls := dev.recorded(); !slices.Equal(calls, []string{tt.want}) {
				t.Errorf("device got %q, want %q", calls, tt.want)
			}
			if len(sent) != 1 || !bytes.Equal(sent[0], success) {
				t.Errorf("sent %x", sent)
			}
		})
	}
}

// TestTransferOutSizes checks an OutputBufferSize larger than the data
// that follows, which is refused, and a smaller one, which sends only
// that many bytes.
func TestTransferOutSizes(t *testing.T) {
	fields := slices.Concat(le32b(0x00000002), le32b(0))
	dev := &urbDevice{}
	sent := runTransfer(t, dev, false, transferBody(0x0009, testRequestID, fields, 4, []byte{1, 2, 3}))
	if calls := dev.recorded(); len(calls) != 0 || len(sent) != 1 || !bytes.Equal(sent[0], invalidParameter) {
		t.Errorf("size past the data: device got %q, sent %x", calls, sent)
	}
	dev = &urbDevice{}
	runTransfer(t, dev, false, transferBody(0x0009, testRequestID, fields, 2, []byte{1, 2, 3}))
	if calls := dev.recorded(); !slices.Equal(calls, []string{"bulk 02 out 0102 10000"}) {
		t.Errorf("size short of the data: device got %q", calls)
	}
}

// TestTransferBufferLimits checks that IN buffers are limited before
// they are allocated: control transfers to the 16-bit wLength, bulk and
// interrupt transfers to the 4 MiB MaximumTransferSize the client
// advertises.
func TestTransferBufferLimits(t *testing.T) {
	control := slices.Concat(le32b(0), le32b(1), []byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xFF})
	bulk := slices.Concat(le32b(0x00000081), le32b(1))
	tests := []struct {
		name     string
		function uint16
		fields   []byte
		size     uint32
		want     string // the device request, "" for a refusal
	}{
		{"control of 65535 bytes", 0x0008, control, 65535, "control 80 06 0100 0000 in 65535 2000"},
		{"control of 65536 bytes", 0x0008, control, 65536, ""},
		{"control of 2^26 bytes", 0x0008, control, 1 << 26, ""},
		{"descriptor of 65536 bytes", 0x000B, slices.Concat([]byte{0, 1}, le16b(0)), 65536, ""},
		{"status of 65536 bytes", 0x0013, slices.Concat(le16b(0), le16b(0)), 65536, ""},
		{"vendor of 65536 bytes", 0x0017, slices.Concat(le32b(1), []byte{0, 1}, le16b(0), le16b(0), le16b(0)), 65536, ""},
		{"configuration of 65536 bytes", 0x0026, nil, 65536, ""},
		{"interface of 65536 bytes", 0x0027, slices.Concat(le16b(0), le16b(0)), 65536, ""},
		{"OS feature descriptor of 65536 bytes", 0x002A, make([]byte, 8), 65536, ""},
		{"bulk of 4 MiB", 0x0009, bulk, 4 << 20, "bulk 81 in 4194304 10000"},
		{"bulk of 4 MiB and a byte", 0x0009, bulk, 4<<20 + 1, ""},
		{"bulk of 2^26 bytes", 0x0009, bulk, 1 << 26, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &urbDevice{}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sent := runTransfer(t, dev, true, transferBody(tt.function, testRequestID, tt.fields, tt.size, nil))
			runtime.ReadMemStats(&after)
			calls := dev.recorded()
			if tt.want != "" {
				if !slices.Equal(calls, []string{tt.want}) {
					t.Errorf("device got %q, want %q", calls, tt.want)
				}
				return
			}
			if len(calls) != 0 || len(sent) != 1 || !bytes.Equal(sent[0], invalidParameter) {
				t.Errorf("device got %q, sent %x; want a refusal", calls, sent)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
				t.Errorf("refusing it allocated %d bytes", used)
			}
		})
	}
}

// isochFields returns TS_URB_ISOCH_TRANSFER fields for endpoint 0x83
// starting at frame 100, with two 192-byte packets.
func isochFields(numPackets uint32) []byte {
	return slices.Concat(le32b(0x00000083), le32b(1), le32b(100), le32b(numPackets), le32b(0),
		le32b(0), le32b(192), le32b(0), le32b(192), le32b(192), le32b(0))
}

// TestIsochCompletion checks TS_URB_ISOCH_TRANSFER_RESULT (MS-RDPEUSB
// 2.2.10.5): StartFrame, NumberOfPackets and ErrorCount follow the
// header whatever the status, then one USBD_ISO_PACKET_DESCRIPTOR
// (Offset, Length, Status) per packet.
func TestIsochCompletion(t *testing.T) {
	const notSupported = 0xC0000E00
	tests := []struct {
		name string
		dev  *urbDevice
		want []byte
	}{
		{"not supported", &urbDevice{status: notSupported,
			isoch: []IsochPacketResult{{Offset: 0, Length: 0, Status: notSupported}, {Offset: 192, Length: 0, Status: notSupported}}},
			completion(notSupported, slices.Concat(le32b(100), le32b(2), le32b(2),
				le32b(0), le32b(0), le32b(notSupported), le32b(192), le32b(0), le32b(notSupported)), nil)},
		{"one packet failed", &urbDevice{isochData: []byte{0xE1, 0xE2},
			isoch: []IsochPacketResult{{Offset: 0, Length: 2, Status: 0}, {Offset: 192, Length: 0, Status: notSupported}}},
			completion(0, slices.Concat(le32b(100), le32b(2), le32b(1),
				le32b(0), le32b(2), le32b(0), le32b(192), le32b(0), le32b(notSupported)), []byte{0xE1, 0xE2})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := runTransfer(t, tt.dev, true, transferBody(0x000A, testRequestID, isochFields(2), 384, nil))
			if calls := tt.dev.recorded(); !slices.Equal(calls, []string{"isoch 83 1 100 [{0 192 0} {192 192 0}] out  5000"}) {
				t.Errorf("device got %q", calls)
			}
			if len(sent) != 1 || !bytes.Equal(sent[0], tt.want) {
				t.Errorf("sent %x\nwant [%x]", sent, tt.want)
			}
		})
	}
}

// TestTransferRequestLimits checks counts and sizes from the server
// that 32-bit arithmetic or a large allocation would get wrong.
func TestTransferRequestLimits(t *testing.T) {
	header := func(cbTsUrb uint32) []byte {
		return slices.Concat(le32b(cbTsUrb), le16b(8), le16b(0x0009), le32b(testRequestID), make([]byte, 12))
	}
	// pipes returns TS_URB_SELECT_INTERFACE fields that count n pipes
	// and hold data for the first `held` of them.
	pipes := func(n, held uint32) []byte {
		return slices.Concat(le32b(0), le16b(uint16(12+12*held)), le16b(0), []byte{0, 0}, le16b(0), le32b(n), make([]byte, 12*held))
	}
	tests := []struct {
		name  string
		body  []byte
		reply []byte // nil for none
	}{
		{"TS_URB two bytes past the body", header(22), nil},
		{"TS_URB without OutputBufferSize", header(20), invalidParameter},
		{"TS_URB of 2^31 bytes", header(0x80000000), nil},
		{"TS_URB of 2^32-4 bytes", header(0xFFFFFFFC), nil},
		{"interface with 2^31 pipes", transferBody(0x0001, testRequestID, pipes(0x80000000, 1), 0, nil), invalidParameter},
		{"interface with 256 pipes", transferBody(0x0001, testRequestID, pipes(256, 256), 0, nil), invalidParameter},
		{"isoch transfer of 2^31 packets", transferBody(0x000A, testRequestID, isochFields(0x80000000), 0, nil), invalidParameter},
		{"isoch transfer of 5460 packets", transferBody(0x000A, testRequestID, isochPackets(5460), 0, nil), invalidParameter},
		{"configuration of 2^22 interfaces", transferBody(0x0000, testRequestID,
			slices.Concat([]byte{1, 0, 0, 0}, le32b(1<<22), make([]byte, 24)), 0, nil), invalidParameter},
		{"configuration whose result passes 65535 bytes", transferBody(0x0000, testRequestID,
			configurationFields(slices.Repeat([]uint32{255}, 13)...), 0, nil), invalidParameter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &urbDevice{}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			sent := runTransfer(t, dev, true, tt.body)
			runtime.ReadMemStats(&after)
			if calls := dev.recorded(); len(calls) != 0 {
				t.Errorf("device got %q", calls)
			}
			switch {
			case tt.reply == nil && len(sent) != 0:
				t.Errorf("sent %x", sent)
			case tt.reply != nil && (len(sent) != 1 || !bytes.Equal(sent[0], tt.reply)):
				t.Errorf("sent %x, want [%x]", sent, tt.reply)
			}
			if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
				t.Errorf("refusing it allocated %d bytes", used)
			}
		})
	}
}

// configurationFields returns TS_URB_SELECT_CONFIGURATION fields for
// interfaces with the given numbers of pipes, then the configuration
// descriptor. The result takes 16 bytes, 16 per interface and 20 per
// pipe: 13 interfaces of 255 pipes take 66 524.
func configurationFields(pipes ...uint32) []byte {
	b := slices.Concat([]byte{1, 0, 0, 0}, le32b(uint32(len(pipes))))
	for i, n := range pipes {
		b = slices.Concat(b, le16b(uint16(12+12*n)), le16b(uint16(n)), []byte{byte(i), 0}, le16b(0), le32b(n), make([]byte, 12*n))
	}
	return append(b, 0x09, 0x02, 0x20, 0x00, byte(len(pipes)), 0x01, 0x00, 0x80, 0x32)
}

// TestSelectConfigurationSize checks the largest configuration whose
// result fits its 16-bit size and the smallest that does not: 15
// interfaces with 3263 pipes take 65 516 bytes, and with 3264 pipes
// 65 536.
func TestSelectConfigurationSize(t *testing.T) {
	fits := append(slices.Repeat([]uint32{255}, 12), 68, 68, 67)
	dev := &urbDevice{}
	sent := runTransfer(t, dev, true, transferBody(0x0000, testRequestID, configurationFields(fits...), 0, nil))
	// CbTsUrbResult, then the TS_URB_RESULT_HEADER: Size, Padding and
	// UsbdStatus.
	header := slices.Concat(le32b(65516), le16b(65516), le16b(0), le32b(0))
	if calls := dev.recorded(); !slices.Equal(calls, []string{"select configuration 1"}) || len(sent) != 1 ||
		len(sent[0]) != 20+65516+8 || !bytes.Equal(sent[0][16:28], header) {
		t.Errorf("3263 pipes: device got %q, sent %d bytes", calls, len(sent[0]))
	}
	dev = &urbDevice{}
	sent = runTransfer(t, dev, true, transferBody(0x0000, testRequestID, configurationFields(append(fits[:14:14], 68)...), 0, nil))
	if calls := dev.recorded(); len(calls) != 0 || len(sent) != 1 || !bytes.Equal(sent[0], invalidParameter) {
		t.Errorf("3264 pipes: device got %q, sent %x", calls, sent)
	}
}

// lengthDevice records the size of the data each OUT transfer sends, and
// the number of isochronous packets, instead of their contents.
type lengthDevice struct{ urbDevice }

// ControlTransfer records the size of the data sent.
func (d *lengthDevice) ControlTransfer(bm, req uint8, _, _ uint16, data []byte, _ uint32) (int, uint32) {
	d.record("control %02x %02x out %d", bm, req, len(data))
	return len(data), 0
}

// BulkOrInterruptTransfer records the size of the data sent.
func (d *lengthDevice) BulkOrInterruptTransfer(ep uint8, data []byte, _ uint32) (int, uint32) {
	d.record("bulk %02x out %d", ep, len(data))
	return len(data), 0
}

// IsochTransfer records the number of packets and answers none.
func (d *lengthDevice) IsochTransfer(ep uint8, _, _ uint32, packets []IsochPacket, _ []byte, _ uint32) ([]IsochPacketResult, []byte, uint32) {
	d.record("isoch %02x %d packets", ep, len(packets))
	return nil, nil, 0
}

// TestTransferOutLimits checks that OUT data is limited like IN buffers:
// control transfers to 65535 bytes, bulk and interrupt transfers to the
// 4 MiB MaximumTransferSize.
func TestTransferOutLimits(t *testing.T) {
	control := slices.Concat(le32b(0), le32b(0), []byte{0x21, 0x09, 0x00, 0x02, 0x00, 0x00, 0xFF, 0xFF})
	bulk := slices.Concat(le32b(0x00000002), le32b(0))
	tests := []struct {
		name     string
		function uint16
		fields   []byte
		size     uint32
		want     string // the device request, "" for a refusal
	}{
		{"control of 65535 bytes", 0x0008, control, 65535, "control 21 09 out 65535"},
		{"control of 65536 bytes", 0x0008, control, 65536, ""},
		{"bulk of 4 MiB", 0x0009, bulk, 4 << 20, "bulk 02 out 4194304"},
		{"bulk of 4 MiB and a byte", 0x0009, bulk, 4<<20 + 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &lengthDevice{}
			sent := runTransfer(t, dev, false, transferBody(tt.function, testRequestID, tt.fields, tt.size, make([]byte, tt.size)))
			calls := dev.recorded()
			if tt.want == "" {
				if len(calls) != 0 || len(sent) != 1 || !bytes.Equal(sent[0], invalidParameter) {
					t.Errorf("device got %q, sent %x; want a refusal", calls, sent)
				}
				return
			}
			if !slices.Equal(calls, []string{tt.want}) || len(sent) != 1 || !bytes.Equal(sent[0], completion(0, nil, nil)) {
				t.Errorf("device got %q, sent %x", calls, sent)
			}
		})
	}
}

// isochPackets returns TS_URB_ISOCH_TRANSFER fields for endpoint 0x83
// with n empty packet descriptors.
func isochPackets(n uint32) []byte {
	return slices.Concat(le32b(0x00000083), le32b(1), le32b(100), le32b(n), le32b(0), make([]byte, 12*n))
}

// TestIsochPacketLimit checks the most packets whose result fits its
// 16-bit size: 5459 reach the device, as TestTransferRequestLimits
// checks that 5460 do not.
func TestIsochPacketLimit(t *testing.T) {
	dev := &lengthDevice{}
	runTransfer(t, dev, true, transferBody(0x000A, testRequestID, isochPackets(5459), 0, nil))
	if calls := dev.recorded(); !slices.Equal(calls, []string{"isoch 83 5459 packets"}) {
		t.Fatalf("device got %q", calls)
	}
}

// gatedDevice holds each bulk transfer until gate is closed.
type gatedDevice struct {
	urbDevice
	gate chan struct{}
}

// BulkOrInterruptTransfer waits for the gate, then records the transfer.
func (d *gatedDevice) BulkOrInterruptTransfer(ep uint8, data []byte, timeout uint32) (int, uint32) {
	<-d.gate
	return d.urbDevice.BulkOrInterruptTransfer(ep, data, timeout)
}

// TestBulkOutCopiesData checks that a bulk OUT transfer, which runs
// after the request handler returns, sends the data it was given even
// when the caller reuses the message buffer meanwhile.
func TestBulkOutCopiesData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dev := &gatedDevice{gate: make(chan struct{})}
		h, _ := newTestHandler()
		ds := &deviceState{dev: dev, channelID: testChannel, reqCompletion: testReqCompletion}
		body := transferBody(0x0009, testRequestID, slices.Concat(le32b(0x00000002), le32b(0)), 3, []byte{0xAA, 0xBB, 0xCC})
		h.handleTransferRequest(testChannel, ds, testMessageID, body, false)
		clear(body)
		close(dev.gate)
		synctest.Wait()
		if calls := dev.recorded(); !slices.Equal(calls, []string{"bulk 02 out aabbcc 10000"}) {
			t.Errorf("device got %q", calls)
		}
	})
}

// TestWriteInterfaceExtraPipes checks an interface whose device listed
// more endpoint descriptors than bNumEndpoints: the result describes
// every pipe it holds instead of writing past its buffer.
func TestWriteInterfaceExtraPipes(t *testing.T) {
	iface := &MSUSBInterface{NumberOfPipes: 1, Pipes: []*MSUSBPipe{{PipeHandle: 1}, {PipeHandle: 2}}}
	got := WriteMSUSBInterfaceResult(iface)
	if len(got) != 56 || !bytes.Equal(got[0:2], le16b(56)) || !bytes.Equal(got[12:16], le32b(2)) {
		t.Fatalf("interface result %x", got)
	}
}
