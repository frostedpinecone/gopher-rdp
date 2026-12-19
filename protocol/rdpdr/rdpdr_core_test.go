package rdpdr

import (
	"bytes"
	"log/slog"
	"slices"
	"testing"
)

// typedDevice is a device of a given type that answers no requests.
type typedDevice struct {
	id, typ uint32
	name    string
}

// ID returns the device ID.
func (d typedDevice) ID() uint32 { return d.id }

// Type returns the device type.
func (d typedDevice) Type() uint32 { return d.typ }

// Name returns the device name.
func (d typedDevice) Name() string { return d.name }

// HandleIRP ignores the request.
func (typedDevice) HandleIRP(*Handler, *IORequest) {}

// newCoreHandler returns a handler for computer "PC" and the messages it
// sends.
func newCoreHandler() (*Handler, *[][]byte) {
	var sent [][]byte
	h := NewHandler(func(p []byte) error {
		sent = append(sent, slices.Clone(p))
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	return h, &sent
}

// pdu builds an RDPDR message from its component, packet ID and body.
func pdu(component, packetID uint16, body ...[]byte) []byte {
	return append(EncodeSharedHeader(component, packetID), slices.Concat(body...)...)
}

// le16 writes a little-endian 16-bit field.
func le16(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }

// TestClientAnnounce checks the Client Announce Reply and Client Name
// Request that answer a Server Announce Request.
func TestClientAnnounce(t *testing.T) {
	h, sent := newCoreHandler()
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDServerAnnounce, le16(1), le16(13), le32(0x1234)))
	want := [][]byte{
		slices.Concat([]byte{0x72, 0x44, 0x43, 0x43}, le16(1), le16(0x0C), le32(0x1234)),
		slices.Concat([]byte{0x72, 0x44, 0x4E, 0x43}, le32(1), le32(0), le32(6), []byte{'P', 0, 'C', 0, 0, 0}),
	}
	if !slices.EqualFunc(*sent, want, bytes.Equal) {
		t.Fatalf("sent %x\nwant %x", *sent, want)
	}
}

// TestCoreCapabilityResponse checks the client's capabilities for every
// device type, after a server general capability set with ioCode1 0x7F
// and after one without it.
func TestCoreCapabilityResponse(t *testing.T) {
	general := slices.Concat(le16(CapGeneralType), le16(44), le32(2), le32(0), le32(0), le16(1), le16(13), le32(0x7F), make([]byte, 20))
	for _, tt := range []struct {
		name    string
		caps    []byte
		ioCode1 uint32
	}{
		{"server ioCode1", slices.Concat(le16(1), le16(0), general), 0x7F},
		{"no general capability", slices.Concat(le16(0), le16(0)), 0xFFFF},
	} {
		h, sent := newCoreHandler()
		for _, d := range []typedDevice{{1, DeviceTypeDisk, "a"}, {2, DeviceTypeSerial, "b"}, {3, DeviceTypePrinter, "c"}, {4, DeviceTypeSmartcard, "d"}} {
			h.devices[d.id] = d
		}
		h.ProcessPDU(pdu(ComponentRDPDR, PakIDServerCoreCap, tt.caps))
		h.ProcessPDU(pdu(ComponentRDPDR, PakIDClientIDConfirm, le16(1), le16(13), le32(9)))
		want := slices.Concat([]byte{0x72, 0x44, 0x50, 0x43}, le16(5), le16(0),
			le16(1), le16(44), le32(2), le32(0), le32(0), le16(1), le16(0x0C), le32(tt.ioCode1), le32(0), le32(7), le32(1), le32(0), le32(1),
			le16(4), le16(8), le32(2),
			le16(3), le16(8), le32(1),
			le16(2), le16(8), le32(1),
			le16(5), le16(8), le32(1))
		if len(*sent) != 2 || !bytes.Equal((*sent)[0], want) {
			t.Errorf("%s: sent %x\nwant %x", tt.name, *sent, want)
		}
	}
}

// TestDriveAnnounce checks the device list with one drive: empty before
// the user logs on, then the drive with its DOS name cut to seven
// characters and its full name as DeviceData.
func TestDriveAnnounce(t *testing.T) {
	h, sent := newCoreHandler()
	h.AddDrive(7, "longsharename", t.TempDir(), false)
	defer h.Close()
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDServerCoreCap, le16(0), le16(0)))
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDClientIDConfirm, le16(1), le16(13), le32(9)))
	h.ProcessPDU(pdu(ComponentRDPDR, PakIDUserLoggedOn))
	want := [][]byte{
		slices.Concat([]byte{0x72, 0x44, 0x41, 0x44}, le32(0)),
		slices.Concat([]byte{0x72, 0x44, 0x41, 0x44}, le32(1), le32(DeviceTypeDisk), le32(7), []byte("longsha\x00"),
			le32(14), []byte("longsharename\x00")),
	}
	if len(*sent) != 3 || !slices.EqualFunc((*sent)[1:], want, bytes.Equal) {
		t.Fatalf("sent %x\nwant %x", *sent, want)
	}
}

// printerCacheEvent builds a printer cache PDU (MS-RDPEPC 2.2.2.3) with
// the given event ID and body.
func printerCacheEvent(eventID uint32, body ...[]byte) []byte {
	return pdu(ComponentPRTYP, PakIDPrnCacheData, le32(eventID), slices.Concat(body...))
}

// cachedConfig returns the configuration a printer holds from the server.
func cachedConfig(t *testing.T, h *Handler, id uint32) []byte {
	t.Helper()
	pd, ok := h.devices[id].(*PrinterDevice)
	if !ok {
		t.Fatalf("device %d is not a printer", id)
	}
	pd.mu.Lock()
	defer pd.mu.Unlock()
	return slices.Clone(pd.cachedConfig)
}

// TestPrinterCacheEvents checks that the server's add and update printer
// events store their configuration data on the printer they name.
func TestPrinterCacheEvents(t *testing.T) {
	h, _ := newCoreHandler()
	h.AddPrinter(3, "Office", "", t.TempDir(), "", false)
	name := utf16z("Office")
	h.ProcessPDU(printerCacheEvent(rdpdrAddPrinterEvent, []byte("PRN0\x00\x00\x00\x00"), le32(0), le32(0),
		le32(uint32(len(name))), le32(3), name, []byte{1, 2, 3}))
	if got := cachedConfig(t, h, 3); !bytes.Equal(got, []byte{1, 2, 3}) {
		t.Errorf("after add: %x", got)
	}
	h.ProcessPDU(printerCacheEvent(rdpdrUpdatePrinterEvent, le32(uint32(len(name))), le32(2), name, []byte{9, 8}))
	if got := cachedConfig(t, h, 3); !bytes.Equal(got, []byte{9, 8}) {
		t.Errorf("after update: %x", got)
	}
	other := utf16z("Other")
	h.ProcessPDU(printerCacheEvent(rdpdrUpdatePrinterEvent, le32(uint32(len(other))), le32(1), other, []byte{7}))
	if got := cachedConfig(t, h, 3); !bytes.Equal(got, []byte{9, 8}) {
		t.Errorf("after another printer's update: %x", got)
	}
}
