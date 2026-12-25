package rdpdr

import (
	"encoding/binary"
	"log/slog"
	"slices"
	"testing"
)

// TestSerialDeviceInterface checks a serial port's ID, type and name.
func TestSerialDeviceInterface(t *testing.T) {
	dev := NewSerialDevice(5, "COM3", "/dev/ttyUSB0", slog.New(slog.DiscardHandler))
	var d Device = dev // verify interface compliance

	if d.ID() != 5 {
		t.Errorf("ID() = %d, want 5", d.ID())
	}
	if d.Type() != DeviceTypeSerial {
		t.Errorf("Type() = 0x%08X, want 0x%08X", d.Type(), DeviceTypeSerial)
	}
	if d.Name() != "COM3" {
		t.Errorf("Name() = %q, want COM3", d.Name())
	}
}

// TestSerialIoctlCodes checks the serial IOCTL codes against ntddser.h.
func TestSerialIoctlCodes(t *testing.T) {
	// Verify IOCTL codes match MS-RDPESP / ntddser.h
	tests := []struct {
		name string
		code uint32
		want uint32
	}{
		{"SET_BAUD_RATE", ioctlSerialSetBaudRate, 0x001B0004},
		{"GET_BAUD_RATE", ioctlSerialGetBaudRate, 0x001B0050},
		{"SET_LINE_CONTROL", ioctlSerialSetLineControl, 0x001B000C},
		{"GET_LINE_CONTROL", ioctlSerialGetLineControl, 0x001B0054},
		{"SET_TIMEOUTS", ioctlSerialSetTimeouts, 0x001B001C},
		{"GET_TIMEOUTS", ioctlSerialGetTimeouts, 0x001B0020},
		{"SET_CHARS", ioctlSerialSetChars, 0x001B005C},
		{"GET_CHARS", ioctlSerialGetChars, 0x001B0058},
		{"SET_HANDFLOW", ioctlSerialSetHandflow, 0x001B0064},
		{"GET_HANDFLOW", ioctlSerialGetHandflow, 0x001B0060},
		{"SET_QUEUE_SIZE", ioctlSerialSetQueueSize, 0x001B0008},
		{"SET_DTR", ioctlSerialSetDTR, 0x001B0024},
		{"CLR_DTR", ioctlSerialClrDTR, 0x001B0028},
		{"SET_RTS", ioctlSerialSetRTS, 0x001B0030},
		{"CLR_RTS", ioctlSerialClrRTS, 0x001B0034},
		{"SET_BREAK_ON", ioctlSerialSetBreakOn, 0x001B0010},
		{"SET_BREAK_OFF", ioctlSerialSetBreakOff, 0x001B0014},
		{"PURGE", ioctlSerialPurge, 0x001B004C},
		{"GET_WAIT_MASK", ioctlSerialGetWaitMask, 0x001B0040},
		{"SET_WAIT_MASK", ioctlSerialSetWaitMask, 0x001B0044},
		{"WAIT_ON_MASK", ioctlSerialWaitOnMask, 0x001B0048},
		{"GET_MODEMSTATUS", ioctlSerialGetModemStatus, 0x001B0068},
		{"GET_DTRRTS", ioctlSerialGetDTRRTS, 0x001B0078},
		{"GET_COMMSTATUS", ioctlSerialGetCommStatus, 0x001B006C},
		{"GET_PROPERTIES", ioctlSerialGetProperties, 0x001B0074},
		{"RESET_DEVICE", ioctlSerialResetDevice, 0x001B002C},
		{"IMMEDIATE_CHAR", ioctlSerialImmediateChar, 0x001B0018},
		{"CONFIG_SIZE", ioctlSerialConfigSize, 0x001B0080},
	}

	for _, tc := range tests {
		if tc.code != tc.want {
			t.Errorf("IOCTL %s = 0x%08X, want 0x%08X", tc.name, tc.code, tc.want)
		}
	}
}

// TestSerialInvalidWaitMask checks that a mask combining RXCHAR with
// unsupported events is refused and leaves the port disabled.
func TestSerialInvalidWaitMask(t *testing.T) {
	var sent [][]byte
	log := slog.New(slog.DiscardHandler)
	h := NewHandler(func(data []byte) error {
		sent = append(sent, slices.Clone(data[12:]))
		return nil
	}, log, "PC")
	dev := NewSerialDevice(1, "COM1", "", log)
	dev.fileID = 7 // none of these requests needs a host serial port
	for _, tc := range []struct {
		code        uint32
		input, want []byte
	}{
		{ioctlSerialSetWaitMask, le32(0xff), slices.Concat(le32(StatusInvalidParameter), le32(0))},
		{ioctlSerialGetWaitMask, nil, slices.Concat(le32(StatusSuccess), le32(4), le32(0))},
		{ioctlSerialWaitOnMask, nil, slices.Concat(le32(StatusInvalidParameter), le32(0))},
	} {
		sent = nil
		payload := slices.Concat(le32(4), le32(uint32(len(tc.input))), le32(tc.code), make([]byte, 20), tc.input)
		dev.HandleIRP(h, &IORequest{DeviceID: 1, FileID: 7, CompletionID: 1, MajorFn: IrpDeviceControl, Payload: payload})
		if len(sent) != 1 || !slices.Equal(sent[0], tc.want) {
			t.Errorf("IOCTL %#x sent %x, want %x", tc.code, sent, tc.want)
		}
	}
}

// TestSerialDeviceErrors reaches the native calls with a valid RDP
// file ID but an invalid host handle, including on Windows. The failed
// settings and reset must leave the last accepted characters intact.
func TestSerialDeviceErrors(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	dev := NewSerialDevice(1, "COM1", "", log)
	dev.fileID = 7
	accepted := [6]byte{1, 2, 3, 4, 17, 19}
	dev.chars = accepted
	var sent [][]byte
	h := NewHandler(func(data []byte) error {
		sent = append(sent, slices.Clone(data[12:]))
		return nil
	}, log, "PC")
	for _, tc := range []struct {
		code  uint32
		input []byte
	}{
		{ioctlSerialSetChars, []byte{2, 3, 4, 5, 6, 7}},
		{ioctlSerialGetChars, nil},
		{ioctlSerialSetHandflow, make([]byte, 16)},
		{ioctlSerialGetHandflow, nil},
		{ioctlSerialGetCommStatus, nil},
		{ioctlSerialResetDevice, nil},
	} {
		sent = nil
		payload := slices.Concat(le32(18), le32(uint32(len(tc.input))), le32(tc.code), make([]byte, 20), tc.input)
		dev.HandleIRP(h, &IORequest{DeviceID: 1, FileID: 7, CompletionID: 1, MajorFn: IrpDeviceControl, Payload: payload})
		if len(sent) != 1 || !slices.Equal(sent[0], slices.Concat(le32(StatusUnsuccessful), le32(0))) {
			t.Errorf("IOCTL %#x sent %x, want a device error with no data", tc.code, sent)
		}
		if dev.chars != accepted {
			t.Errorf("IOCTL %#x changed characters to %x", tc.code, dev.chars)
		}
	}
}

// TestSerialGetProperties checks the SERIAL_COMMPROP a port reports.
func TestSerialGetProperties(t *testing.T) {
	var sent [][]byte
	sendFn := func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}

	h := NewHandler(sendFn, slog.New(slog.DiscardHandler), "PC")
	dev := NewSerialDevice(1, "COM1", "/dev/null", slog.New(slog.DiscardHandler))

	dev.ioctlGetProperties(h, &IORequest{DeviceID: 1, CompletionID: 1})

	if len(sent) != 1 {
		t.Fatalf("expected 1 response, got %d", len(sent))
	}
	resp := sent[0]
	status := binary.LittleEndian.Uint32(resp[12:16])
	if status != StatusSuccess {
		t.Fatalf("status = 0x%08X, want SUCCESS", status)
	}

	// Output data should be 4 (OutputBufferLength) + 64 (COMMPROP) = 68 bytes in output
	outLen := binary.LittleEndian.Uint32(resp[16:20])
	if outLen != 64 {
		t.Errorf("OutputBufferLength = %d, want 64", outLen)
	}

	// Verify PacketLength field in COMMPROP
	packetLen := binary.LittleEndian.Uint16(resp[20:22])
	if packetLen != 64 {
		t.Errorf("COMMPROP.PacketLength = %d, want 64", packetLen)
	}
}

// TestSerialDeviceListAnnounce checks a serial port's DEVICE_ANNOUNCE.
func TestSerialDeviceListAnnounce(t *testing.T) {
	var sent [][]byte
	sendFn := func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}

	h := NewHandler(sendFn, slog.New(slog.DiscardHandler), "PC")
	h.serverCapGenVer = GeneralCapVersion2
	h.AddSerial(10, "COM3", "/dev/ttyUSB0")

	h.sendDeviceListFiltered(true)

	if len(sent) != 1 {
		t.Fatalf("expected 1 PDU, got %d", len(sent))
	}

	pdu := sent[0]
	numDevices := binary.LittleEndian.Uint32(pdu[4:8])
	if numDevices != 1 {
		t.Fatalf("device count = %d, want 1", numDevices)
	}

	// Device type should be serial
	devType := binary.LittleEndian.Uint32(pdu[8:12])
	if devType != DeviceTypeSerial {
		t.Errorf("device type = 0x%08X, want 0x%08X", devType, DeviceTypeSerial)
	}

	// Device ID
	devID := binary.LittleEndian.Uint32(pdu[12:16])
	if devID != 10 {
		t.Errorf("device ID = %d, want 10", devID)
	}

	// DeviceDataLength — port devices use null-terminated ASCII
	dataLen := binary.LittleEndian.Uint32(pdu[24:28])
	if dataLen != 5 { // "COM3" + null = 5 bytes
		t.Errorf("deviceDataLength = %d, want 5", dataLen)
	}

	// DeviceData should be "COM3\x00"
	devData := pdu[28 : 28+dataLen]
	if string(devData) != "COM3\x00" {
		t.Errorf("deviceData = %q, want COM3\\x00", string(devData))
	}
}

// TestSerialCapPortAdvertised checks that a serial port adds the port
// capability set.
func TestSerialCapPortAdvertised(t *testing.T) {
	var sent [][]byte
	sendFn := func(data []byte) error {
		cp := make([]byte, len(data))
		copy(cp, data)
		sent = append(sent, cp)
		return nil
	}

	h := NewHandler(sendFn, slog.New(slog.DiscardHandler), "PC")
	h.AddSerial(1, "COM1", "/dev/ttyS0")

	h.sendCoreCapResponse()

	if len(sent) != 1 {
		t.Fatalf("expected 1 PDU, got %d", len(sent))
	}

	pdu := sent[0]
	numCaps := binary.LittleEndian.Uint16(pdu[4:6])
	if numCaps != 3 {
		t.Errorf("numCaps = %d, want 3 (general + drive + port)", numCaps)
	}

	// Walk capabilities and find CapPortType
	off := 8
	foundPort := false
	for i := 0; i < int(numCaps) && off+4 <= len(pdu); i++ {
		capType := binary.LittleEndian.Uint16(pdu[off : off+2])
		capLen := binary.LittleEndian.Uint16(pdu[off+2 : off+4])
		if capType == CapPortType {
			foundPort = true
		}
		off += int(capLen)
	}
	if !foundPort {
		t.Error("CapPortType not found in capability response")
	}
}
