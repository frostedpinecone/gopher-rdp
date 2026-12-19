//go:build !linux

package urbdrc

import "errors"

// OpenUSBDeviceByAddr is not available on this platform.
func OpenUSBDeviceByAddr(uint8, uint8) (USBDevice, error) {
	return nil, errors.New("USB device access not supported on this platform")
}

// OpenUSBDevicesByVIDPID is not available on this platform.
func OpenUSBDevicesByVIDPID(uint16, uint16) ([]USBDevice, error) {
	return nil, errors.New("USB device enumeration not supported on this platform")
}

// OpenLinuxUSBDevice is not available on non-Linux platforms.
func OpenLinuxUSBDevice(uint8, uint8) (*LinuxUSBDevice, error) {
	return nil, errors.New("USB device access not supported on this platform")
}

// EnumerateUSBDevices is not available on non-Linux platforms.
func EnumerateUSBDevices(uint16, uint16) ([]*LinuxUSBDevice, error) {
	return nil, errors.New("USB device enumeration not supported on this platform")
}

// OpenUSBDevicesAuto is not available on non-Linux platforms.
func OpenUSBDevicesAuto([]uint8) ([]USBDevice, error) {
	return nil, errors.New("USB device enumeration not supported on this platform")
}

// LinuxUSBDevice stub for non-Linux builds.
type LinuxUSBDevice struct{}

// Descriptor returns an empty descriptor: there is no device.
func (d *LinuxUSBDevice) Descriptor() DeviceDescriptor { return DeviceDescriptor{} }

// Path returns an empty path.
func (d *LinuxUSBDevice) Path() string { return "" }

// BusAddr returns zeros.
func (d *LinuxUSBDevice) BusAddr() (uint8, uint8) { return 0, 0 }

// IsComposite reports false.
func (d *LinuxUSBDevice) IsComposite() bool { return false }

// DeviceText returns no text.
func (d *LinuxUSBDevice) DeviceText() string { return "" }

// DetachKernelDriver does nothing.
func (d *LinuxUSBDevice) DetachKernelDriver() error { return nil }

// SelectConfiguration does nothing.
func (d *LinuxUSBDevice) SelectConfiguration(uint8) error { return nil }

// SelectInterface does nothing.
func (d *LinuxUSBDevice) SelectInterface(uint8, uint8) error { return nil }

// ControlTransfer reports control transfers as not supported.
func (d *LinuxUSBDevice) ControlTransfer(uint8, uint8, uint16, uint16, []byte, uint32) (int, uint32) {
	return -1, usbdStatusNotSupported
}

// BulkOrInterruptTransfer reports bulk transfers as not supported.
func (d *LinuxUSBDevice) BulkOrInterruptTransfer(uint8, []byte, uint32) (int, uint32) {
	return -1, usbdStatusNotSupported
}

// IsochTransfer reports isochronous transfers as not supported.
func (d *LinuxUSBDevice) IsochTransfer(uint8, uint32, uint32, []IsochPacket, []byte, uint32) ([]IsochPacketResult, []byte, uint32) {
	return nil, nil, usbdStatusNotSupported
}

// ClearHalt does nothing.
func (d *LinuxUSBDevice) ClearHalt(uint8) error { return nil }

// CancelTransfer does nothing.
func (d *LinuxUSBDevice) CancelTransfer(uint32) {}

// GetActiveConfig returns no configuration.
func (d *LinuxUSBDevice) GetActiveConfig() *MSUSBConfig { return nil }

// CompleteConfig returns cfg unchanged.
func (d *LinuxUSBDevice) CompleteConfig(cfg *MSUSBConfig) *MSUSBConfig { return cfg }

// Close does nothing.
func (d *LinuxUSBDevice) Close() {}
