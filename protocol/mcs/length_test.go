package mcs

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"strings"
	"testing"
)

// TestConnectLengths checks the enclosing and final field lengths separately.
func TestConnectLengths(t *testing.T) {
	packet := []byte{
		0x7f, 0x66, 36, 0x0a, 1, 0, 2, 1, 17,
		0x30, 24, 2, 1, 34, 2, 1, 2, 2, 1, 0, 2, 1, 1,
		2, 1, 0, 2, 1, 1, 2, 1, 100, 2, 1, 2,
		4, 2, 0xab, 0xcd,
	}
	log := slog.Default()
	cr, err := DecodeConnectResponse(log, packet)
	if err != nil || cr.CalledConnectID != 17 || cr.DomainParameters.MaxMCSPDUSize != 100 {
		t.Fatalf("complete response: %+v, %v", cr, err)
	}
	for _, tc := range []struct {
		index int
		value byte
	}{
		{2, 35}, {2, 37}, {35, 0x24}, {36, 1}, {36, 3},
	} {
		data := bytes.Clone(packet)
		data[tc.index] = tc.value
		if got, err := DecodeConnectResponse(log, data); err == nil || got != nil {
			t.Errorf("accepted byte %d set to %d: %+v, %v", tc.index, tc.value, got, err)
		}
	}
	clear(packet)
	if !bytes.Equal(cr.UserData, []byte{0xab, 0xcd}) {
		t.Errorf("retained user data = %x", cr.UserData)
	}
}

// TestUserIDBounds checks the ID offset in both directions.
func TestUserIDBounds(t *testing.T) {
	log := slog.Default()
	id, err := DecodeAttachUserConfirm(log, []byte{0x2e, 0, 0xfc, 0x16})
	if err != nil || id != 65535 {
		t.Fatalf("last user ID = %d, %v", id, err)
	}
	if id, err := DecodeAttachUserConfirm(log, []byte{0x2e, 0, 0xfc, 0x17}); err == nil {
		t.Errorf("accepted wrapped ID %d", id)
	}
	if data := EncodeChannelJoinRequest(1000, 1003); data != nil {
		t.Errorf("encoded join for invalid user: %x", data)
	}
	if data := EncodeSendDataRequest(1000, 1003, nil); data != nil {
		t.Errorf("encoded data for invalid user: %x", data)
	}
}

// TestSendLengths checks both directions against independent length bytes.
func TestSendLengths(t *testing.T) {
	for _, tc := range []struct {
		size   int
		length []byte
	}{
		{0, []byte{0}}, {127, []byte{127}}, {128, []byte{0x80, 0x80}},
		{16383, []byte{0xbf, 0xff}}, {16384, []byte{0xc0, 0}}, {32767, []byte{0xff, 0xff}},
	} {
		payload := bytes.Repeat([]byte{0x5a}, tc.size)
		want := append([]byte{0x64, 0, 9, 3, 0xeb, 0x70}, tc.length...)
		want = append(want, payload...)
		got := EncodeSendDataRequest(1010, 1003, payload)
		if !bytes.Equal(got, want) {
			t.Errorf("size %d: request starts %x, length %d", tc.size, got[:min(len(got), 9)], len(got))
		}

		want[0] = 0x68
		id, data, err := DecodeSendDataIndication(slog.Default(), want)
		if err != nil || id != 1003 || !bytes.Equal(data, payload) {
			t.Errorf("size %d: channel %d, got %d bytes, %v", tc.size, id, len(data), err)
		}
	}
	if got := EncodeSendDataRequest(1001, 1003, make([]byte, 32768)); got != nil {
		t.Errorf("oversized request returned %d bytes", len(got))
	}
	if got := AppendSendDataHeader(nil, 1001, 1003, -1); got != nil {
		t.Errorf("negative size returned header %x", got)
	}
}

// TestGCCLengths checks the two nested length fields and the server key.
func TestGCCLengths(t *testing.T) {
	for _, tc := range []struct {
		size         int
		outer, inner []byte
	}{
		{114, []byte{127}, []byte{114}},
		{115, []byte{0x80, 0x80}, []byte{115}},
		{127, []byte{0x80, 140}, []byte{127}},
		{128, []byte{0x80, 142}, []byte{0x80, 128}},
		{32753, []byte{0xff, 0xff}, []byte{0xff, 0xf1}},
	} {
		want := append([]byte{0, 5, 0, 0x14, 0x7c, 0, 1}, tc.outer...)
		want = append(want, 0, 8, 0, 0x10, 0, 1, 0xc0, 0, 'D', 'u', 'c', 'a')
		want = append(want, tc.inner...)
		got := EncodeGCCConferenceCreateRequest(make([]byte, tc.size))
		if len(got) != len(want)+tc.size || !bytes.HasPrefix(got, want) {
			t.Errorf("size %d: header %x, want %x", tc.size, got[:min(len(got), len(want))], want)
		}
	}
	if got := EncodeGCCConferenceCreateRequest(make([]byte, 32754)); got != nil {
		t.Errorf("oversized conference request returned %d bytes", len(got))
	}
	header := []byte{0, 5, 0, 0x14, 'M', 'c', 'D', 'n'}
	if _, err := DecodeGCCConferenceCreateResponse(append(header, 0x80)); err == nil {
		t.Error("accepted incomplete two-byte GCC length")
	}
	got, err := DecodeGCCConferenceCreateResponse(append(header, 0x80, 3, 1, 2))
	if err != nil || !bytes.Equal(got, []byte{1, 2}) {
		t.Errorf("overstated GCC length returned %x, %v", got, err)
	}
}

// TestServerChannels checks the count within its own network block.
func TestServerChannels(t *testing.T) {
	log := slog.Default()
	data := []byte{3, 12, 10, 0, 0xeb, 3, 1, 0, 0xec, 3}
	_, _, net, err := DecodeServerData(log, data)
	if err != nil || len(net.ChannelIDs) != 1 || net.ChannelIDs[0] != 1004 {
		t.Fatalf("complete channel list: %+v, %v", net, err)
	}
	for _, packet := range [][]byte{
		{3, 12, 4, 0},
		{3, 12, 10, 0, 0xeb, 3, 2, 0, 0xec, 3, 1, 12, 8, 0, 1, 0, 8, 0},
		append(bytes.Clone(data), 1, 12, 8, 0),
	} {
		if _, _, got, err := DecodeServerData(log, packet); err == nil || got != nil {
			t.Errorf("accepted incomplete blocks %x: %+v, %v", packet, got, err)
		}
	}
}

// TestGCCBlockLimits checks the largest complete lists and one more entry.
func TestGCCBlockLimits(t *testing.T) {
	monitors := &ClientMonitorData{Monitors: make([]MonitorDef, 3276)}
	monitors.Monitors[0] = MonitorDef{Left: -1920, Top: -2, Right: -1, Bottom: 1077}
	block := monitors.EncodeBlock()
	if len(block) != 65532 || binary.LittleEndian.Uint16(block[2:]) != 65532 {
		t.Fatalf("largest monitor block: %d bytes", len(block))
	}
	want := []byte{0x80, 0xf8, 0xff, 0xff, 0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x35, 4, 0, 0}
	if !bytes.Equal(block[12:28], want) {
		t.Errorf("monitor coordinates = %x, want %x", block[12:28], want)
	}
	monitors.Monitors = append(monitors.Monitors, MonitorDef{})
	if monitors.EncodeBlock() != nil || monitors.Encode() != nil {
		t.Error("accepted oversized monitor block")
	}

	network := &ClientNetworkData{Channels: make([]ChannelDef, 5460)}
	block = network.EncodeBlock()
	if len(block) != 65528 || binary.LittleEndian.Uint16(block[2:]) != 65528 {
		t.Fatalf("largest network block: %d bytes", len(block))
	}
	network.Channels = append(network.Channels, ChannelDef{})
	if network.EncodeBlock() != nil || network.Encode() != nil {
		t.Error("accepted oversized network block")
	}
}

// TestCoreUTF16 checks surrogate pairs next to the fixed-field terminator.
func TestCoreUTF16(t *testing.T) {
	core := &ClientCoreData{
		ClientName:          strings.Repeat("x", 13) + "😀z",
		KeyboardType:        0x12345678,
		ImeFileName:         strings.Repeat("a", 30) + "😀",
		PostBeta2ColorDepth: 0xca03,
		ClientDigProductID:  strings.Repeat("😀", 17),
		ConnectionType:      6,
	}
	data := core.Encode()
	if len(data) != 212 {
		t.Fatalf("got %d bytes, want 212", len(data))
	}
	if got := data[46:56]; !bytes.Equal(got, []byte{0x3d, 0xd8, 0, 0xde, 0, 0, 0x78, 0x56, 0x34, 0x12}) {
		t.Errorf("client name boundary = %x", got)
	}
	if got := data[124:130]; !bytes.Equal(got, []byte{0, 0, 0, 0, 3, 0xca}) {
		t.Errorf("IME boundary = %x", got)
	}
	if got := data[198:207]; !bytes.Equal(got, []byte{0x3d, 0xd8, 0, 0xde, 0, 0, 0, 0, 6}) {
		t.Errorf("product ID boundary = %x", got)
	}
}

// FuzzSendData checks agreement between the MCS sender and receiver.
func FuzzSendData(f *testing.F) {
	for _, size := range []uint16{0, 127, 128, 16384, 32767} {
		f.Add(size, uint16(1003))
	}
	f.Fuzz(func(t *testing.T, n, channel uint16) {
		payload := bytes.Repeat([]byte{0xab}, int(n&0x7fff))
		packet := EncodeSendDataRequest(1001, channel, payload)
		if len(packet) < 7 || packet[0] != 0x64 {
			t.Fatalf("invalid request for %d bytes", len(payload))
		}
		packet[0] = 0x68
		got, data, err := DecodeSendDataIndication(slog.Default(), packet)
		if err != nil || got != channel || !bytes.Equal(payload, data) {
			t.Fatalf("sent %d bytes on %d, received %d bytes on %d, %v", len(payload), channel, len(data), got, err)
		}
	})
}
