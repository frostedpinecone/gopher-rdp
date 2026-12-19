package urbdrc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// Values the transfer tests give the device, the channel and the
// request, each distinct.
const (
	testReqCompletion = 0x55
	testMessageID     = 0x77
	testRequestID     = 0x1234
	testChannel       = 9
)

// urbDevice is a USB device that records each request it receives and
// answers IN requests with reply.
type urbDevice struct {
	mockUSBDevice
	mu     sync.Mutex
	calls  []string
	reply  []byte
	status uint32
	active *MSUSBConfig
	isoch  []IsochPacketResult
	// isochData is the data an isochronous IN transfer returns.
	isochData []byte
}

// recordf notes one request the device received.
func (d *urbDevice) recordf(format string, args ...any) {
	d.mu.Lock()
	d.calls = append(d.calls, fmt.Sprintf(format, args...))
	d.mu.Unlock()
}

// recorded returns the requests received so far.
func (d *urbDevice) recorded() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

// ControlTransfer records the setup packet and the data sent, or the
// size of the buffer to fill.
func (d *urbDevice) ControlTransfer(bm, req uint8, value, index uint16, data []byte, timeout uint32) (int, uint32) {
	if bm&0x80 != 0 {
		d.recordf("control %02x %02x %04x %04x in %d %d", bm, req, value, index, len(data), timeout)
		return copy(data, d.reply), d.status
	}
	d.recordf("control %02x %02x %04x %04x out %x %d", bm, req, value, index, data, timeout)
	return len(data), d.status
}

// BulkOrInterruptTransfer records the endpoint and the data sent, or the
// size of the buffer to fill.
func (d *urbDevice) BulkOrInterruptTransfer(ep uint8, data []byte, timeout uint32) (int, uint32) {
	if ep&0x80 != 0 {
		d.recordf("bulk %02x in %d %d", ep, len(data), timeout)
		return copy(data, d.reply), d.status
	}
	d.recordf("bulk %02x out %x %d", ep, data, timeout)
	return len(data), d.status
}

// IsochTransfer records the request and returns the programmed results.
func (d *urbDevice) IsochTransfer(ep uint8, flags, start uint32, packets []IsochPacket, data []byte, timeout uint32) ([]IsochPacketResult, []byte, uint32) {
	d.recordf("isoch %02x %x %d %v out %x %d", ep, flags, start, packets, data, timeout)
	return d.isoch, d.isochData, d.status
}

// ClearHalt records the endpoint.
func (d *urbDevice) ClearHalt(ep uint8) error { d.recordf("clear halt %02x", ep); return nil }

// CancelTransfer records the request ID.
func (d *urbDevice) CancelTransfer(id uint32) { d.recordf("cancel %d", id) }

// SelectConfiguration records the configuration value.
func (d *urbDevice) SelectConfiguration(v uint8) error {
	d.recordf("select configuration %d", v)
	return nil
}

// SelectInterface records the interface and alternate setting.
func (d *urbDevice) SelectInterface(n, alt uint8) error {
	d.recordf("select interface %d %d", n, alt)
	return nil
}

// GetActiveConfig returns the programmed active configuration.
func (d *urbDevice) GetActiveConfig() *MSUSBConfig { return d.active }

// CompleteConfig gives every interface and pipe distinct handles and
// descriptor values, as a backend fills them in.
func (d *urbDevice) CompleteConfig(cfg *MSUSBConfig) *MSUSBConfig {
	cfg.ConfigurationHandle = 0xC0C0C0C0
	for i, ifc := range cfg.Interfaces {
		ifc.InterfaceHandle = 0x1F000000 | uint32(i)
		ifc.BInterfaceClass, ifc.BInterfaceSubClass, ifc.BInterfaceProtocol = 0x08, 0x06, 0x50
		for j, p := range ifc.Pipes {
			p.PipeHandle = 0x2E000000 | uint32(i)<<8 | uint32(j)
			p.BEndpointAddress = 0x81 + uint8(j)
			p.BInterval = 0x0A
			p.PipeType = 2
		}
	}
	return cfg
}

// transferBody builds a TRANSFER_IN_REQUEST or TRANSFER_OUT_REQUEST
// after its shared header (MS-RDPEUSB 2.2.6.7 and 2.2.6.8): CbTsUrb, the
// TS_URB header and fields, OutputBufferSize and any output data.
func transferBody(function uint16, requestField uint32, fields []byte, outputSize uint32, output []byte) []byte {
	cb := 8 + len(fields)
	b := binary.LittleEndian.AppendUint32(nil, uint32(cb))
	b = binary.LittleEndian.AppendUint16(b, uint16(cb))
	b = binary.LittleEndian.AppendUint16(b, function)
	b = binary.LittleEndian.AppendUint32(b, requestField)
	b = append(b, fields...)
	b = binary.LittleEndian.AppendUint32(b, outputSize)
	return append(b, output...)
}

// le16 and le32 write little-endian fields for test messages.
func le16b(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }

// le32b writes a little-endian 32-bit field.
func le32b(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

// completion builds the URB_COMPLETION, or URB_COMPLETION_NO_DATA when
// output is nil, that answers the test request (MS-RDPEUSB 2.2.7.2 and
// 2.2.7.3). result follows the TS_URB_RESULT_HEADER.
func completion(status uint32, result, output []byte) []byte {
	fn := uint32(0x101)
	if output == nil {
		fn = 0x102
	}
	size := 8 + len(result)
	b := slices.Concat(le32b(0x40000000|testReqCompletion), le32b(testMessageID), le32b(fn), le32b(testRequestID),
		le32b(uint32(size)), le16b(uint16(size)), le16b(0), le32b(status), result,
		le32b(0), le32b(uint32(len(output))))
	return append(b, output...)
}

// runTransfer sends one transfer request to a handler for dev and
// returns the messages the handler sent once every transfer finished.
// A panic in the handler fails the test, as a malformed request must
// not crash the client.
func runTransfer(t *testing.T, dev USBDevice, in bool, body []byte) [][]byte {
	t.Helper()
	var sent [][]byte
	synctest.Test(t, func(t *testing.T) {
		h, out := newTestHandler()
		ds := &deviceState{dev: dev, channelID: testChannel, reqCompletion: testReqCompletion}
		func() {
			defer func() {
				if v := recover(); v != nil {
					t.Errorf("handler panicked: %v", v)
				}
			}()
			h.handleTransferRequest(testChannel, ds, testMessageID, body, in)
		}()
		synctest.Wait()
		for _, p := range *out {
			sent = append(sent, p.data)
		}
	})
	return sent
}

// replyData is what the test device returns for IN requests.
var replyData = []byte{0xD0, 0xD1, 0xD2}

// TestTransferInRequests sends each supported URB function as a
// TRANSFER_IN_REQUEST and checks the request the device receives and
// the completion the server gets.
func TestTransferInRequests(t *testing.T) {
	setup := []byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 0x12, 0x00}
	vendor := func(flags uint32) []byte {
		return slices.Concat(le32b(flags), []byte{0, 0x42}, le16b(0x1234), le16b(0x0001), le16b(0))
	}
	data := completion(0, nil, replyData)
	two := completion(0, nil, replyData[:2]) // the buffer holds two bytes
	one := completion(0, nil, replyData[:1])
	success := completion(0, nil, nil)
	tests := []struct {
		name     string
		function uint16
		fields   []byte
		size     uint32
		want     string // the device request, "" for none
		reply    []byte
	}{
		{"control", 0x0008, slices.Concat(le32b(0), le32b(1), setup), 18, "control 80 06 0100 0000 in 18 2000", data},
		{"control ex", 0x0032, slices.Concat(le32b(0), le32b(1), le32b(500), []byte{0xC0, 0x33, 0x34, 0x12, 0x78, 0x56, 4, 0}), 4,
			"control c0 33 1234 5678 in 4 500", data},
		{"control ex default timeout", 0x0032, slices.Concat(le32b(0), le32b(1), le32b(0), setup), 18, "control 80 06 0100 0000 in 18 2000", data},
		{"descriptor from device", 0x000B, slices.Concat([]byte{2, 3}, le16b(0x0409)), 255, "control 80 06 0302 0409 in 255 2000", data},
		{"descriptor from interface", 0x0028, slices.Concat([]byte{0, 0x21}, le16b(0)), 9, "control 81 06 2100 0000 in 9 2000", data},
		{"descriptor from endpoint", 0x0024, slices.Concat([]byte{1, 0x05}, le16b(0)), 7, "control 82 06 0501 0000 in 7 2000", data},
		{"status from device", 0x0013, slices.Concat(le16b(0), le16b(0)), 2, "control 80 00 0000 0000 in 2 2000", two},
		{"status from interface", 0x0014, slices.Concat(le16b(3), le16b(0)), 2, "control 81 00 0000 0003 in 2 2000", two},
		{"status from endpoint", 0x0015, slices.Concat(le16b(0x81), le16b(0)), 2, "control 82 00 0000 0081 in 2 2000", two},
		{"status from other", 0x0021, slices.Concat(le16b(1), le16b(0)), 2, "control 83 00 0000 0001 in 2 2000", two},
		{"vendor device", 0x0017, vendor(1), 8, "control c0 42 1234 0001 in 8 2000", data},
		{"vendor interface", 0x0018, vendor(1), 8, "control c1 42 1234 0001 in 8 2000", data},
		{"vendor endpoint", 0x0019, vendor(1), 8, "control c2 42 1234 0001 in 8 2000", data},
		{"vendor other", 0x0020, vendor(1), 8, "control c3 42 1234 0001 in 8 2000", data},
		{"class device", 0x001A, vendor(1), 8, "control a0 42 1234 0001 in 8 2000", data},
		{"class interface", 0x001B, vendor(1), 8, "control a1 42 1234 0001 in 8 2000", data},
		{"class endpoint", 0x001C, vendor(1), 8, "control a2 42 1234 0001 in 8 2000", data},
		{"class other", 0x001F, vendor(1), 8, "control a3 42 1234 0001 in 8 2000", data},
		{"get configuration", 0x0026, nil, 1, "control 80 08 0000 0000 in 1 2000", one},
		{"get interface", 0x0027, slices.Concat(le16b(2), le16b(0)), 1, "control 81 0a 0000 0002 in 1 2000", one},
		{"OS feature descriptor", 0x002A, slices.Concat([]byte{0x01, 3, 0}, le16b(4), []byte{0, 0, 0}), 16,
			"control c1 01 0300 0004 in 16 2000", data},
		{"bulk", 0x0009, slices.Concat(le32b(0x00000081), le32b(1)), 64, "bulk 81 in 64 10000", data},
		{"pipe cancel", 0x0002, le32b(0x00000081), 0, "cancel 0", success},
		{"reset pipe and clear stall", 0x001E, le32b(0x00000002), 0, "clear halt 02", success},
		{"reset pipe", 0x0030, le32b(0x00000083), 0, "clear halt 83", success},
		{"clear stall", 0x0031, le32b(0x00000004), 0, "clear halt 04", success},
		{"unknown function", 0x00FF, nil, 0, "", completion(0x80000200, nil, nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dev := &urbDevice{reply: replyData}
			sent := runTransfer(t, dev, true, transferBody(tt.function, testRequestID, tt.fields, tt.size, nil))
			if calls := dev.recorded(); (tt.want == "" && len(calls) != 0) || (tt.want != "" && !slices.Equal(calls, []string{tt.want})) {
				t.Errorf("device got %q, want %q", calls, tt.want)
			}
			if len(sent) != 1 || !bytes.Equal(sent[0], tt.reply) {
				t.Errorf("sent %x\nwant [%x]", sent, tt.reply)
			}
		})
	}
}

// TestTransferNoAck checks that a request whose RequestId has the
// NoAck bit still reaches the device but gets no completion.
func TestTransferNoAck(t *testing.T) {
	dev := &urbDevice{reply: replyData}
	setup := []byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 0x12, 0x00}
	sent := runTransfer(t, dev, true, transferBody(0x0008, 0x80000000|testRequestID, slices.Concat(le32b(0), le32b(1), setup), 18, nil))
	if calls := dev.recorded(); len(calls) != 1 || len(sent) != 0 {
		t.Fatalf("device got %q, sent %x; want one request and no completion", calls, sent)
	}
}

// TestFrameNumber checks the GET_CURRENT_FRAME_NUMBER result: the low
// 32 bits of the milliseconds since 1970. synctest's clock starts at
// 2000-01-01 UTC, 946 684 800 000 ms, whose low 32 bits are 0x6ACFAC00.
func TestFrameNumber(t *testing.T) {
	sent := runTransfer(t, &urbDevice{}, true, transferBody(0x0007, testRequestID, nil, 0, nil))
	if want := completion(0, le32b(0x6ACFAC00), nil); len(sent) != 1 || !bytes.Equal(sent[0], want) {
		t.Fatalf("sent %x, want [%x]", sent, want)
	}
}

// selectConfigurationFields returns TS_URB_SELECT_CONFIGURATION fields for one
// interface with two pipes, followed by the configuration descriptor.
func selectConfigurationFields() []byte {
	pipe := func(maxPacket uint16, maxTransfer, flags uint32) []byte {
		return slices.Concat(le16b(maxPacket), le16b(0), le32b(maxTransfer), le32b(flags))
	}
	iface := slices.Concat(le16b(12+2*12), le16b(2), []byte{0, 0}, le16b(0), le32b(2),
		pipe(64, 0x10000, 0), pipe(512, 0x20000, 1))
	config := []byte{0x09, 0x02, 0x20, 0x00, 0x01, 0x01, 0x00, 0x80, 0x32}
	return slices.Concat([]byte{1, 0, 0, 0}, le32b(1), iface, config)
}

// interfaceResult is the TS_USBD_INTERFACE_INFORMATION_RESULT that the
// test device's CompleteConfig gives interface i, with pipes given as
// maximum packet size, transfer size and flags.
func interfaceResult(i uint8, pipes ...[3]uint32) []byte {
	b := slices.Concat(le16b(uint16(16+20*len(pipes))), []byte{i, 0, 0x08, 0x06, 0x50, 0},
		le32b(0x1F000000|uint32(i)), le32b(uint32(len(pipes))))
	for j, p := range pipes {
		b = slices.Concat(b, le16b(uint16(p[0])), []byte{0x81 + uint8(j), 0x0A}, le32b(2),
			le32b(0x2E000000|uint32(i)<<8|uint32(j)), le32b(p[1]), le32b(p[2]))
	}
	return b
}

// TestSelectConfiguration checks the selected configuration value and
// the TS_URB_SELECT_CONFIGURATION_RESULT with the backend's handles.
func TestSelectConfiguration(t *testing.T) {
	dev := &urbDevice{}
	sent := runTransfer(t, dev, true, transferBody(0x0000, testRequestID, selectConfigurationFields(), 0, nil))
	want := completion(0, slices.Concat(le32b(0xC0C0C0C0), le32b(1),
		interfaceResult(0, [3]uint32{64, 0x10000, 0}, [3]uint32{512, 0x20000, 1})), nil)
	if calls := dev.recorded(); !slices.Equal(calls, []string{"select configuration 1"}) || len(sent) != 1 || !bytes.Equal(sent[0], want) {
		t.Fatalf("device got %q, sent %x\nwant %x", calls, sent, want)
	}
}

// growDevice is a backend whose completed configuration gives its first
// interface 256 pipes, more than a result can describe.
type growDevice struct{ urbDevice }

// CompleteConfig adds pipes to the first interface until it has 256.
func (d *growDevice) CompleteConfig(cfg *MSUSBConfig) *MSUSBConfig {
	iface := cfg.Interfaces[0]
	for len(iface.Pipes) < 256 {
		iface.Pipes = append(iface.Pipes, &MSUSBPipe{})
	}
	return cfg
}

// TestSelectConfigurationRefusals checks a select configuration sent
// as an OUT request, one without a valid descriptor, and one that the
// backend completes with more pipes than a result can describe.
func TestSelectConfigurationRefusals(t *testing.T) {
	if sent := runTransfer(t, &urbDevice{}, false, transferBody(0x0000, testRequestID, selectConfigurationFields(), 0, nil)); len(sent) != 1 ||
		!bytes.Equal(sent[0], completion(0x80000300, nil, nil)) {
		t.Errorf("OUT request: sent %x", sent)
	}
	unconfigure := slices.Concat([]byte{0, 0, 0, 0}, le32b(0))
	if sent := runTransfer(t, &urbDevice{}, true, transferBody(0x0000, testRequestID, unconfigure, 0, nil)); len(sent) != 1 ||
		!bytes.Equal(sent[0], completion(0, make([]byte, 8), nil)) {
		t.Errorf("no descriptor: sent %x", sent)
	}
	dev := &growDevice{}
	sent := runTransfer(t, dev, true, transferBody(0x0000, testRequestID, selectConfigurationFields(), 0, nil))
	if calls := dev.recorded(); !slices.Equal(calls, []string{"select configuration 1"}) || len(sent) != 1 ||
		!bytes.Equal(sent[0], completion(0x80000500, nil, nil)) {
		t.Errorf("256 completed pipes: device got %q, sent %x", calls, sent)
	}
}

// TestSelectInterface checks the alternate setting chosen and the
// TS_URB_SELECT_INTERFACE_RESULT filled from the active configuration.
func TestSelectInterface(t *testing.T) {
	active := &MSUSBConfig{Interfaces: []*MSUSBInterface{{
		InterfaceNumber: 1, InterfaceHandle: 0x1F000001, BInterfaceClass: 0x08, BInterfaceSubClass: 0x06, BInterfaceProtocol: 0x50,
		NumberOfPipes: 1,
		Pipes: []*MSUSBPipe{{MaximumPacketSize: 512, BEndpointAddress: 0x81, BInterval: 0x0A, PipeType: 2,
			PipeHandle: 0x2E000100, MaximumTransferSize: 0x400000}},
	}}}
	dev := &urbDevice{active: active}
	fields := slices.Concat(le32b(0xC0C0C0C0), le16b(12), le16b(0), []byte{1, 2}, le16b(0), le32b(0))
	sent := runTransfer(t, dev, true, transferBody(0x0001, testRequestID, fields, 0, nil))
	want := completion(0, slices.Concat(le16b(36), []byte{1, 2, 0x08, 0x06, 0x50, 0}, le32b(0x1F000001), le32b(1),
		le16b(512), []byte{0x81, 0x0A}, le32b(2), le32b(0x2E000100), le32b(0x400000), le32b(0)), nil)
	if calls := dev.recorded(); !slices.Equal(calls, []string{"select interface 1 2"}) || len(sent) != 1 || !bytes.Equal(sent[0], want) {
		t.Fatalf("device got %q, sent %x\nwant %x", calls, sent, want)
	}
}

// TestSelectInterfacePipeLimit checks an active interface with 256
// pipes, more than a result can describe: the request fails instead of
// writing past the result.
func TestSelectInterfacePipeLimit(t *testing.T) {
	pipes := make([]*MSUSBPipe, 256)
	for i := range pipes {
		pipes[i] = &MSUSBPipe{}
	}
	dev := &urbDevice{active: &MSUSBConfig{Interfaces: []*MSUSBInterface{{InterfaceNumber: 1, NumberOfPipes: 256, Pipes: pipes}}}}
	fields := slices.Concat(le32b(0xC0C0C0C0), le16b(12), le16b(0), []byte{1, 2}, le16b(0), le32b(0))
	sent := runTransfer(t, dev, true, transferBody(0x0001, testRequestID, fields, 0, nil))
	if calls := dev.recorded(); !slices.Equal(calls, []string{"select interface 1 2"}) || len(sent) != 1 ||
		!bytes.Equal(sent[0], completion(0x80000500, nil, nil)) {
		t.Fatalf("device got %q, sent %x", calls, sent)
	}
}

// TestMSUSBConfigRoundTrip checks that a configuration read from the
// wire keeps every field, and how it is written back.
func TestMSUSBConfigRoundTrip(t *testing.T) {
	fields := selectConfigurationFields()
	cfg, n := ReadMSUSBConfig(fields[8:], 1)
	if cfg == nil || n != len(fields)-8-3 || cfg.BConfigurationValue != 1 || cfg.WTotalLength != 0x20 || len(cfg.Interfaces) != 1 {
		t.Fatalf("read %+v, %d bytes", cfg, n)
	}
	ifc := cfg.Interfaces[0]
	if ifc.Length != 36 || ifc.NumberOfPipesExpected != 2 || ifc.NumberOfPipes != 2 || len(ifc.Pipes) != 2 ||
		ifc.Pipes[1].MaximumPacketSize != 512 || ifc.Pipes[1].MaximumTransferSize != 0x20000 || ifc.Pipes[1].PipeFlags != 1 {
		t.Fatalf("interface %+v, pipes %+v %+v", ifc, ifc.Pipes[0], ifc.Pipes[1])
	}
}
