package urbdrc

import (
	"bytes"
	"slices"
	"testing"
)

// textDevice is a USB device with a description and a choice of being
// composite.
type textDevice struct {
	mockUSBDevice
	composite bool
	text      string
}

// IsComposite reports the configured choice.
func (d *textDevice) IsComposite() bool { return d.composite }

// DeviceText returns the configured description.
func (d *textDevice) DeviceText() string { return d.text }

// newTextDevice returns a device 1234:5678 at bus 3, address 9, port
// path "1-4".
func newTextDevice(composite bool, text string) *textDevice {
	return &textDevice{
		mockUSBDevice: mockUSBDevice{
			desc: DeviceDescriptor{IDVendor: 0x1234, IDProduct: 0x5678, BCDDevice: 0x0102, BCDUSB: 0x0200,
				BDeviceClass: 0x08, BDeviceSubClass: 0x06, BDeviceProtocol: 0x50},
			path: "1-4", busNum: 3, devAddr: 9,
		},
		composite: composite, text: text,
	}
}

// wide encodes ASCII strings as UTF-16LE, each null-terminated.
func wide(strs ...string) []byte {
	var b []byte
	for _, s := range strs {
		for _, c := range []byte(s) {
			b = append(b, c, 0)
		}
		b = append(b, 0, 0)
	}
	return b
}

// counted prefixes UTF-16LE text with its character count.
func counted(text []byte) []byte {
	return slices.Concat(le32b(uint32(len(text)/2)), text)
}

// TestAddDevice checks the ADD_DEVICE message for a single-function and
// a composite device: instance, hardware, compatibility and container
// IDs, then USB_DEVICE_CAPABILITIES.
func TestAddDevice(t *testing.T) {
	ids := []string{`USB\Class_08&SubClass_06&Prot_50`, `USB\Class_08&SubClass_06`, `USB\Class_08`}
	composite := []string{`USB\DevClass_00&SubClass_00&Prot_00`, `USB\DevClass_00&SubClass_00`, `USB\DevClass_00`, `USB\COMPOSITE`}
	for _, tt := range []struct {
		name      string
		composite bool
		compat    []string
	}{{"single function", false, ids}, {"composite", true, composite}} {
		t.Run(tt.name, func(t *testing.T) {
			h, sent := newTestHandler()
			h.sendAddDevice(testChannel, &deviceState{dev: newTextDevice(tt.composite, ""), usbDeviceID: 0x21})
			want := slices.Concat(le32b(0x40000001), le32b(0), le32b(0x101), le32b(1), le32b(0x21),
				counted(wide("5c312d34-0000-0000-0000-000000000000")),
				counted(slices.Concat(wide(`USB\VID_1234&PID_5678&REV_0102`, `USB\VID_1234&PID_5678`), []byte{0, 0})),
				counted(slices.Concat(wide(tt.compat...), []byte{0, 0})),
				counted(wide("{31323334-3536-3738-312d-340000000000}")),
				le32b(28), le32b(2), le32b(0x600), le32b(0x0200), le32b(0), le32b(1), le32b(0x50))
			if len(*sent) != 1 || (*sent)[0].channelID != testChannel || !bytes.Equal((*sent)[0].data, want) {
				t.Fatalf("sent %x\nwant %x", *sent, want)
			}
		})
	}
}

// TestQueryDeviceText checks the description, its fallback, the
// location and an unknown text type.
func TestQueryDeviceText(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		textType uint32
		want     string
	}{
		{"description", "Cam", 0, "Cam"},
		{"description fallback", "", 0, "USB Device (VID_1234&PID_5678)"},
		{"location", "Cam", 1, "Port_#0009.Hub_#0003"},
		{"unknown type", "Cam", 5, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, sent := newTestHandler()
			ds := &deviceState{dev: newTextDevice(false, tt.text), usbDeviceID: 0x21}
			h.handleQueryDeviceText(testChannel, ds, testMessageID, slices.Concat(le32b(tt.textType), le32b(0x409)))
			want := slices.Concat(le32b(0x80000021), le32b(testMessageID), counted(wide(tt.want)), le32b(0))
			if len(*sent) != 1 || !bytes.Equal((*sent)[0].data, want) {
				t.Fatalf("sent %x\nwant %x", *sent, want)
			}
		})
	}
}
