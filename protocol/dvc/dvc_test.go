package dvc

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
)

// TestCbIDSize checks the one-, two- and four-byte boundaries.
func TestCbIDSize(t *testing.T) {
	tests := []struct {
		id   uint32
		want byte
	}{
		{0, 0},
		{0xFF, 0},
		{0x100, 1},
		{0xFFFF, 1},
		{0x10000, 2},
		{0xFFFFFFFF, 2},
	}
	for _, tt := range tests {
		got := cbIDSize(tt.id)
		if got != tt.want {
			t.Errorf("cbIDSize(0x%X) = %d, want %d", tt.id, got, tt.want)
		}
	}
}

// TestChannelIDRoundTrip checks ID values and byte counts.
func TestChannelIDRoundTrip(t *testing.T) {
	tests := []struct {
		id   uint32
		cbID byte
	}{
		{0, 0},
		{42, 0},
		{255, 0},
		{256, 1},
		{1000, 1},
		{65535, 1},
		{65536, 2},
		{0xDEADBEEF, 2},
	}
	for _, tt := range tests {
		buf := make([]byte, 4)
		n := putChannelID(buf, tt.cbID, tt.id)
		got, m := getChannelID(buf[:n], tt.cbID)
		if got != tt.id || m != n {
			t.Errorf("roundtrip(0x%X, cbID=%d): got 0x%X (read %d bytes, wrote %d)",
				tt.id, tt.cbID, got, m, n)
		}
	}
}

// TestNarrowID checks that unrepresentable IDs leave the output intact.
func TestNarrowID(t *testing.T) {
	for _, tt := range []struct {
		id    uint32
		width byte
	}{
		{256, 0},
		{65536, 1},
	} {
		buf := []byte{0xab, 0xcd}
		if n := putChannelID(buf, tt.width, tt.id); n != 0 || !bytes.Equal(buf, []byte{0xab, 0xcd}) {
			t.Fatalf("ID %d wrote %d bytes: %x", tt.id, n, buf)
		}
		if n := putChannelID(buf, tt.width, tt.id-1); n != channelIDLen(tt.width) || buf[0] != 0xff {
			t.Fatalf("last fitting ID %d wrote %d bytes: %x", tt.id-1, n, buf)
		}
	}
}

// TestHandleCaps checks the server version and client response.
func TestHandleCaps(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	// Server caps PDU: cmd=Caps(0x50), pad, version=2
	pdu := []byte{CmdCaps << 4, 0x00, 0x02, 0x00}
	h.ProcessPDU(pdu)

	if h.version != 2 {
		t.Errorf("version = %d, want 2", h.version)
	}
	if sent == nil {
		t.Fatal("no response sent")
	}
	if len(sent) < 4 {
		t.Fatalf("response too short: %d bytes", len(sent))
	}
	respCmd := (sent[0] >> 4) & 0x0F
	if respCmd != CmdCaps {
		t.Errorf("response cmd = 0x%02X, want 0x%02X", respCmd, CmdCaps)
	}
	respVer := binary.LittleEndian.Uint16(sent[2:4])
	if respVer != 2 {
		t.Errorf("response version = %d, want 2", respVer)
	}
}

// TestHandleCreateAccept checks the reply and registration for a new channel.
func TestHandleCreateAccept(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	var gotName string
	var gotCh *DynChannel
	h.OnChannel(func(name string, ch *DynChannel) {
		gotName = name
		gotCh = ch
		ch.SetHandler(func([]byte) {}) // accept the channel
	})

	// Create PDU: cmd=Create, cbID=0, channelID=5, name="TestChannel\0"
	name := "TestChannel"
	pdu := make([]byte, 1+1+len(name)+1)
	pdu[0] = CmdCreate << 4 // cbID=0
	pdu[1] = 5              // channelID (1 byte for cbID=0)
	copy(pdu[2:], name)
	pdu[2+len(name)] = 0 // null terminator

	h.ProcessPDU(pdu)

	if gotName != name {
		t.Errorf("channel name = %q, want %q", gotName, name)
	}
	if gotCh == nil {
		t.Fatal("channel not created")
	}
	if gotCh.ID != 5 {
		t.Errorf("channel ID = %d, want 5", gotCh.ID)
	}

	// Verify create response was sent with status=0 (success)
	if sent == nil {
		t.Fatal("no create response sent")
	}
	respCmd := (sent[0] >> 4) & 0x0F
	if respCmd != CmdCreate {
		t.Errorf("response cmd = 0x%02X, want 0x%02X", respCmd, CmdCreate)
	}
	status := binary.LittleEndian.Uint32(sent[2:6])
	if status != 0 {
		t.Errorf("create status = 0x%08X, want 0 (success)", status)
	}

	// Channel should be stored
	if _, ok := h.channels[5]; !ok {
		t.Error("channel 5 should be stored in handler")
	}
}

// TestHandleCreateReject checks that a rejected channel is not stored.
func TestHandleCreateReject(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	// Explicitly reject the channel in callback
	h.OnChannel(func(_ string, ch *DynChannel) {
		ch.Reject()
	})

	name := "UnsupportedChannel"
	pdu := make([]byte, 1+1+len(name)+1)
	pdu[0] = CmdCreate << 4
	pdu[1] = 8
	copy(pdu[2:], name)
	pdu[2+len(name)] = 0

	h.ProcessPDU(pdu)

	if sent == nil {
		t.Fatal("no create response sent")
	}
	status := binary.LittleEndian.Uint32(sent[2:6])
	if status != 0xC0000001 {
		t.Errorf("create status = 0x%08X, want 0xC0000001 (rejected)", status)
	}

	// Channel should NOT be stored
	if _, ok := h.channels[8]; ok {
		t.Error("rejected channel should not be stored")
	}
}

// TestHandleCreateDefaultAccept checks acceptance with a no-op callback.
func TestHandleCreateDefaultAccept(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	// Callback does nothing — channel should still be accepted (default)
	h.OnChannel(func(string, *DynChannel) {})

	name := "SomeChannel"
	pdu := make([]byte, 1+1+len(name)+1)
	pdu[0] = CmdCreate << 4
	pdu[1] = 3
	copy(pdu[2:], name)
	pdu[2+len(name)] = 0

	h.ProcessPDU(pdu)

	if sent == nil {
		t.Fatal("no create response sent")
	}
	status := binary.LittleEndian.Uint32(sent[2:6])
	if status != 0 {
		t.Errorf("create status = 0x%08X, want 0 (accepted)", status)
	}
	if _, ok := h.channels[3]; !ok {
		t.Error("channel 3 should be stored")
	}
}

// TestHandleData checks delivery to a channel with a one-byte ID.
func TestHandleData(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), 1600)

	var received []byte
	ch := &DynChannel{ID: 10, Name: "test"}
	ch.SetHandler(func(data []byte) {
		received = make([]byte, len(data))
		copy(received, data)
	})
	h.channels[10] = ch

	// Data PDU: cmd=Data, cbID=0, channelID=10, payload="hello"
	h.ProcessPDU([]byte{CmdData << 4, 10, 'h', 'e', 'l', 'l', 'o'})

	if string(received) != "hello" {
		t.Errorf("received = %q, want %q", received, "hello")
	}
}

// TestHandleDataFirst checks delivery after both fragments arrive.
func TestHandleDataFirst(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), 1600)

	var received []byte
	ch := &DynChannel{ID: 3, Name: "test"}
	ch.SetHandler(func(data []byte) {
		received = make([]byte, len(data))
		copy(received, data)
	})
	h.channels[3] = ch

	// DataFirst PDU: cmd=DataFirst, cbID=0, Sp=0, channelID=3, totalLen=10, first 5 bytes
	h.ProcessPDU([]byte{CmdDataFirst << 4, 3, 10, 'h', 'e', 'l', 'l', 'o'})

	if received != nil {
		t.Error("should not have delivered yet (only 5 of 10 bytes)")
	}

	// Data PDU with remaining 5 bytes
	h.ProcessPDU([]byte{CmdData << 4, 3, 'w', 'o', 'r', 'l', 'd'})

	if string(received) != "helloworld" {
		t.Errorf("reassembled = %q, want %q", received, "helloworld")
	}
}

// TestHandleClose checks that closing the channel removes its ID.
func TestHandleClose(t *testing.T) {
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), 1600)
	h.channels[7] = &DynChannel{ID: 7, Name: "test"}

	pdu := []byte{CmdClose << 4, 7}
	h.ProcessPDU(pdu)

	if _, ok := h.channels[7]; ok {
		t.Error("channel should have been removed")
	}
}

// TestSendData checks the command, channel ID and payload.
func TestSendData(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	err := h.SendData(42, []byte("payload"))
	if err != nil {
		t.Fatalf("SendData error: %v", err)
	}
	if sent == nil {
		t.Fatal("nothing sent")
	}

	// Parse header
	cmd := (sent[0] >> 4) & 0x0F
	cbID := sent[0] & 0x03
	if cmd != CmdData {
		t.Errorf("cmd = 0x%02X, want 0x%02X", cmd, CmdData)
	}
	if cbID != 0 {
		t.Errorf("cbID = %d, want 0 (channelID=42 fits in 1 byte)", cbID)
	}
	if sent[1] != 42 {
		t.Errorf("channelID = %d, want 42", sent[1])
	}
	if string(sent[2:]) != "payload" {
		t.Errorf("payload = %q, want %q", sent[2:], "payload")
	}
}

// TestSendData2ByteID checks the two-byte channel ID encoding.
func TestSendData2ByteID(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	err := h.SendData(300, []byte("x"))
	if err != nil {
		t.Fatalf("SendData error: %v", err)
	}

	cbID := sent[0] & 0x03
	if cbID != 1 {
		t.Errorf("cbID = %d, want 1 (channelID=300 needs 2 bytes)", cbID)
	}
	id := binary.LittleEndian.Uint16(sent[1:3])
	if id != 300 {
		t.Errorf("channelID = %d, want 300", id)
	}
}

// TestSendData4ByteID checks the four-byte channel ID encoding.
func TestSendData4ByteID(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	err := h.SendData(100000, []byte("y"))
	if err != nil {
		t.Fatalf("SendData error: %v", err)
	}

	cbID := sent[0] & 0x03
	if cbID != 2 {
		t.Errorf("cbID = %d, want 2 (channelID=100000 needs 4 bytes)", cbID)
	}
	id := binary.LittleEndian.Uint32(sent[1:5])
	if id != 100000 {
		t.Errorf("channelID = %d, want 100000", id)
	}
}

// TestCapsVersionClamp keeps the offered version and caps the reply.
func TestCapsVersionClamp(t *testing.T) {
	var sent []byte
	h := NewHandler(func(data []byte) error {
		sent = make([]byte, len(data))
		copy(sent, data)
		return nil
	}, slog.New(slog.DiscardHandler), 1600)

	// Server sends version 10 — we should clamp to 3
	pdu := []byte{CmdCaps << 4, 0x00, 0x0A, 0x00}
	h.ProcessPDU(pdu)

	if h.version != 10 {
		t.Errorf("stored version = %d, want 10", h.version)
	}
	respVer := binary.LittleEndian.Uint16(sent[2:4])
	if respVer != 3 {
		t.Errorf("response version = %d, want 3 (clamped)", respVer)
	}
}

// TestMalformedChannelID distinguishes a missing ID from channel zero.
func TestMalformedChannelID(t *testing.T) {
	var delivered []string
	var creates, closes int
	h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), 0)
	h.OnChannel(func(_ string, ch *DynChannel) {
		creates++
		ch.SetHandler(func(data []byte) { delivered = append(delivered, string(data)) })
		ch.OnClose(func() { closes++ })
	})
	h.ProcessPDU([]byte{CmdCreate << 4, 0, 'a', 0})
	h.ProcessPDU([]byte{CmdData << 4, 0, 'x'})
	if creates != 1 || !slices.Equal(delivered, []string{"x"}) {
		t.Fatal("valid channel zero did not open and receive data")
	}

	h.ProcessPDU([]byte{CmdCreate<<4 | 2, 'b', 0})
	h.ProcessPDU([]byte{CmdCreate << 4, 1, 'c'})
	h.ProcessPDU([]byte{CmdData<<4 | 1, 'y'})
	h.ProcessPDU([]byte{CmdData<<4 | 3, 0, 'z'})
	h.ProcessPDU([]byte{CmdClose<<4 | 2, 0})
	h.ProcessPDU([]byte{CmdData << 4, 0, 'w'})
	if creates != 1 || closes != 0 || !slices.Equal(delivered, []string{"x", "w"}) {
		t.Fatalf("malformed fields affected channel zero: opens %d, closes %d, data %q", creates, closes, delivered)
	}
	h.ProcessPDU([]byte{CmdClose << 4, 0})
	if closes != 1 {
		t.Fatalf("valid close fired %d callbacks", closes)
	}
}

// TestChannelIDReuse attempts to take over an ID halfway through a
// message. A duplicate used to open B and deliver A's last byte to it.
func TestChannelIDReuse(t *testing.T) {
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		return nil
	}, slog.New(slog.DiscardHandler), 0)
	var events []string
	h.OnChannel(func(name string, ch *DynChannel) {
		events = append(events, "setup "+name)
		ch.OnOpen(func() { events = append(events, "open "+name) })
		ch.SetHandler(func(data []byte) { events = append(events, name+string(data)) })
		ch.OnClose(func() { events = append(events, "close "+name) })
	})
	h.ProcessPDU([]byte{0x10, 4, 'A', 0})
	first := h.ProcessPDU([]byte{0x20, 4, 2, '1'})
	if first == nil || !first.Partial() || !slices.Equal(events, []string{"setup A", "open A"}) {
		t.Fatalf("first channel did not start a message: %v", events)
	}
	// The same numeric ID may be encoded with another width.
	createB := []byte{0x11, 4, 0, 'B', 0}
	h.ProcessPDU(createB)
	got := h.ProcessPDU([]byte{0x30, 4, '2'})
	h.ProcessPDU([]byte{0x40, 4})
	h.ProcessPDU(createB)
	second := h.ProcessPDU([]byte{0x30, 4, '3'})
	h.ProcessPDU([]byte{0x40, 4})
	want := []string{"setup A", "open A", "A12", "close A", "setup B", "open B", "B3", "close B"}
	replies := [][]byte{{0x10, 4, 0, 0, 0, 0}, {0x11, 4, 0, 1, 0, 0, 0xc0}, {0x11, 4, 0, 0, 0, 0, 0}}
	if got != first || second == nil || second == first || !slices.Equal(events, want) ||
		!slices.EqualFunc(sent, replies, bytes.Equal) {
		t.Fatalf("channel ownership: events %q, replies %x", events, sent)
	}
}

// TestLocalCloseDuringCreate holds a successful reply in the transport.
// A close must wait for registration before removing that channel.
func TestLocalCloseDuringCreate(t *testing.T) {
	var sent [][]byte
	blocked, release := make(chan struct{}), make(chan struct{})
	h := NewHandler(func(data []byte) error {
		sent = append(sent, bytes.Clone(data))
		if len(sent) == 1 {
			close(blocked)
			<-release
		}
		return nil
	}, slog.New(slog.DiscardHandler), 0)
	created := make(chan struct{})
	go func() {
		h.ProcessPDU([]byte{0x10, 4, 'A', 0})
		close(created)
	}()
	select {
	case <-created:
		t.Fatal("creation did not reach the transport")
	case <-blocked:
	}
	unlocked := h.sendMu.TryLock()
	if unlocked {
		h.sendMu.Unlock()
	}
	started, closed := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		closed <- h.CloseChannel(4)
	}()
	<-started
	close(release)
	<-created
	err := <-closed
	h.ProcessPDU([]byte{0x10, 4, 'B', 0})
	ch := h.ProcessPDU([]byte{0x30, 4, 'x'})
	want := [][]byte{{0x10, 4, 0, 0, 0, 0}, {0x40, 4}, {0x10, 4, 0, 0, 0, 0}}
	if unlocked || err != nil || ch == nil || ch.Name != "B" || !slices.EqualFunc(sent, want, bytes.Equal) {
		t.Fatalf("unlocked %t, close %v, channel %v, wire %x", unlocked, err, ch, sent)
	}
}

// TestCreateWriteFailure checks registration at the reply boundary.
func TestCreateWriteFailure(t *testing.T) {
	var replies, opens int
	h := NewHandler(func([]byte) error {
		replies++
		if replies == 1 {
			return io.ErrShortWrite
		}
		return nil
	}, slog.New(slog.DiscardHandler), 0)
	h.OnChannel(func(_ string, ch *DynChannel) {
		ch.OnOpen(func() { opens++ })
	})
	create := []byte{CmdCreate << 4, 4, 'a', 0}
	h.ProcessPDU(create)
	if replies != 1 || opens != 0 || h.channels[4] != nil {
		t.Fatalf("failed reply: writes %d, opens %d, channel %v", replies, opens, h.channels[4])
	}
	h.ProcessPDU(create)
	if replies != 2 || opens != 1 || h.channels[4] == nil {
		t.Fatalf("retry: writes %d, opens %d, channel %v", replies, opens, h.channels[4])
	}
}

// TestFragmentBounds checks that failed messages release pending state.
func TestFragmentBounds(t *testing.T) {
	for _, tt := range []struct {
		name string
		bad  []byte
	}{
		{"missing length", []byte{CmdDataFirst << 4, 9}},
		{"reserved length", []byte{CmdDataFirst<<4 | 3<<2, 9, 0}},
		{"above limit", []byte{CmdDataFirst<<4 | 2<<2, 9, 1, 0, 0, 4, 'q'}},
		{"long first", []byte{CmdDataFirst << 4, 9, 1, 'x', 'y'}},
		{"long continuation", []byte{CmdData << 4, 9, 'x', 'y'}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHandler(func([]byte) error { return nil }, slog.New(slog.DiscardHandler), 0)
			ch := &DynChannel{ID: 9, reassemBuf: make([]byte, 0, 4)}
			h.channels[ch.ID] = ch
			var got []string
			ch.SetHandler(func(data []byte) { got = append(got, string(data)) })
			h.ProcessPDU([]byte{CmdDataFirst << 4, 9, 2, 'a'})
			if ch.reassemTotal != 2 || string(ch.reassemBuf) != "a" {
				t.Fatal("first fragment was not buffered")
			}
			backing := ch.reassemBuf[:4]
			h.ProcessPDU(tt.bad)
			if len(got) != 0 || ch.reassemTotal != 0 || len(ch.reassemBuf) != 0 || backing[1] != 0 {
				t.Fatalf("bad fragment: delivered %q, total %d, storage %x", got, ch.reassemTotal, backing)
			}
			h.ProcessPDU([]byte{CmdData << 4, 9, 'b'})
			if !slices.Equal(got, []string{"b"}) {
				t.Fatalf("next message delivered as %q", got)
			}
		})
	}
}

// TestFragmentRoundTrip checks length widths and small chunk limits.
func TestFragmentRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		id    uint32
		size  int
		limit int
		first byte
	}{
		{0, 7, 3, 0x20}, // first header fills the chunk
		{256, 256, 31, 0x25},
		{65536, 65536, 1600, 0x2a},
	} {
		log := slog.New(slog.DiscardHandler)
		receiver := NewHandler(nil, log, 0)
		var got [][]byte
		ch := &DynChannel{ID: tt.id}
		ch.SetHandler(func(data []byte) { got = append(got, bytes.Clone(data)) })
		receiver.channels[tt.id] = ch
		count := 0
		sender := NewHandler(func(packet []byte) error {
			if len(packet) > tt.limit || (count == 0 && packet[0] != tt.first) {
				t.Fatalf("ID %d, packet %d: size %d, header %x", tt.id, count, len(packet), packet[0])
			}
			count++
			receiver.ProcessPDU(packet)
			return nil
		}, log, tt.limit)
		data := make([]byte, tt.size)
		for i := range data {
			data[i] = byte(i % 251)
		}
		if err := sender.SendData(tt.id, data); err != nil {
			t.Fatal(err)
		}
		if count < 2 || len(got) != 1 || !bytes.Equal(got[0], data) {
			t.Fatalf("ID %d: sent %d packets, got %d messages", tt.id, count, len(got))
		}
		sender.maxPDUPayload = 2
		before := count
		if err := sender.SendData(tt.id, data); err == nil || count != before {
			t.Fatalf("ID %d: impossible header sent %d packets, err %v", tt.id, count-before, err)
		}
	}
}

// TestConcurrentFragments holds the first write during a second send.
func TestConcurrentFragments(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var mu sync.Mutex
	var got []string
	receiver := NewHandler(nil, log, 0)
	ch := &DynChannel{ID: 1}
	ch.SetHandler(func(data []byte) { got = append(got, string(data)) })
	receiver.channels[ch.ID] = ch

	started := make(chan struct{})
	release := make(chan struct{})
	sender := NewHandler(func(data []byte) error {
		mu.Lock()
		receiver.ProcessPDU(data)
		mu.Unlock()
		if data[0]>>4 == CmdDataFirst {
			close(started)
			<-release
		}
		return nil
	}, log, 5)
	done := make(chan error, 2)
	go func() { done <- sender.SendData(1, []byte("abcdef")) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("send ended before its first fragment: %v", err)
	}
	unlocked := sender.sendMu.TryLock()
	if unlocked {
		sender.sendMu.Unlock()
	}
	second := make(chan struct{})
	go func() {
		close(second)
		done <- sender.SendData(1, []byte("z"))
	}()
	<-second
	close(release)
	errFirst, errSecond := <-done, <-done
	if unlocked || errFirst != nil || errSecond != nil || !slices.Equal(got, []string{"abcdef", "z"}) {
		t.Fatalf("unlocked %t, send errors %v and %v, got %q", unlocked, errFirst, errSecond, got)
	}
}
