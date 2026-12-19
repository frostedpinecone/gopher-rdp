//go:build linux

package urbdrc

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Linux usbdevfs ioctl numbers.
const (
	usbdevfsControl         = 0xC0185500 // USBDEVFS_CONTROL
	usbdevfsBulk            = 0xC0185502 // USBDEVFS_BULK
	usbdevfsSetInterface    = 0x80085504 // USBDEVFS_SETINTERFACE
	usbdevfsSetConfig       = 0x80045505 // USBDEVFS_SETCONFIGURATION
	usbdevfsGetDriver       = 0x41045508 // USBDEVFS_GETDRIVER
	usbdevfsClaimInterface  = 0x8004550F // USBDEVFS_CLAIMINTERFACE
	usbdevfsRelease         = 0x80045510 // USBDEVFS_RELEASEINTERFACE
	usbdevfsIoctl           = 0xC0005512 | unsafe.Sizeof(usbdevfsIoctlReq{})<<16
	usbdevfsClearHalt       = 0x80045515 // USBDEVFS_CLEAR_HALT
	usbdevfsDisconnect      = 0x5516     // USBDEVFS_DISCONNECT inside USBDEVFS_IOCTL
	usbdevfsDisconnectClaim = 0x8108551B // USBDEVFS_DISCONNECT_CLAIM
)

// usbdevfsDisconnectClaimExceptDriver protects the named driver.
const usbdevfsDisconnectClaimExceptDriver = 0x02

// usbdevfsGetDriverReq matches struct usbdevfs_getdriver.
type usbdevfsGetDriverReq struct {
	Interface uint32
	Driver    [256]byte
}

// usbdevfsIoctlReq matches struct usbdevfs_ioctl. The native pointer
// width also determines the size encoded in USBDEVFS_IOCTL.
type usbdevfsIoctlReq struct {
	Interface int32
	Code      int32
	Data      uintptr
}

// usbdevfsDisconnectClaimReq matches struct usbdevfs_disconnect_claim.
type usbdevfsDisconnectClaimReq struct {
	Interface uint32
	Flags     uint32
	Driver    [256]byte
}

// usbdevfsCtrlTransfer matches struct usbdevfs_ctrltransfer.
type usbdevfsCtrlTransfer struct {
	BRequestType uint8
	BRequest     uint8
	WValue       uint16
	WIndex       uint16
	WLength      uint16
	Timeout      uint32
	Data         uintptr
}

// usbdevfsBulkTransfer matches struct usbdevfs_bulktransfer.
type usbdevfsBulkTransfer struct {
	Ep      uint32
	Len     uint32
	Timeout uint32
	Data    uintptr
}

// usbdevfsSetInterfaceReq matches struct usbdevfs_setinterface.
type usbdevfsSetInterfaceReq struct {
	Interface  uint32
	AltSetting uint32
}

// LinuxUSBDevice implements USBDevice using Linux usbdevfs.
type LinuxUSBDevice struct {
	fd        int
	busNum    uint8
	devAddr   uint8
	sysfsDir  string // e.g. /sys/bus/usb/devices/1-4
	desc      DeviceDescriptor
	rawDesc   [18]byte // raw device descriptor bytes
	composite bool

	// Cached active configuration
	configDesc []byte
	interfaces []uint8 // distinct bInterfaceNumber values
	claimed    []uint8

	// Interface requests use the current fd, including after a reset.
	ioctl func(request uintptr, arg unsafe.Pointer) syscall.Errno
}

// OpenLinuxUSBDevice opens a USB device by bus number and device address.
func OpenLinuxUSBDevice(busNum, devAddr uint8) (*LinuxUSBDevice, error) {
	devNode := fmt.Sprintf("/dev/bus/usb/%03d/%03d", busNum, devAddr)
	fd, err := syscall.Open(devNode, syscall.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", devNode, err)
	}

	dev := &LinuxUSBDevice{
		fd:      fd,
		busNum:  busNum,
		devAddr: devAddr,
	}
	dev.ioctl = dev.deviceIOCTL

	// Read device descriptor (first 18 bytes of device node)
	n, err := syscall.Pread(fd, dev.rawDesc[:], 0)
	if err != nil || n < 18 {
		return nil, errors.Join(fmt.Errorf("read device descriptor: %w", err), syscall.Close(fd))
	}
	dev.parseDescriptor()
	dev.sysfsDir = dev.findSysfsDir()
	if err := dev.readConfigDescriptor(); err != nil {
		return nil, errors.Join(err, syscall.Close(fd))
	}

	// Detach kernel drivers and claim all interfaces. For devices using the
	// UAS driver (USB 3.0 storage), detaching causes a device reset and
	// re-enumeration with a new address. We detect this and reopen.
	if err := dev.detachAndClaim(); err != nil {
		return nil, errors.Join(fmt.Errorf("claim interfaces: %w", err), syscall.Close(dev.fd))
	}

	return dev, nil
}

// detachAndClaim detaches kernel drivers, claims interfaces, and reopens
// the device if it re-enumerated (common for USB 3.0 UAS devices whose
// driver disconnect triggers a port reset).
func (d *LinuxUSBDevice) detachAndClaim() error {
	if err := d.claimAllInterfaces(false); err != nil {
		return err
	}

	// Check if the device re-enumerated (UAS driver disconnect causes
	// an async port reset on USB 3.0). Poll for up to 2 seconds.
	for range 10 {
		time.Sleep(200 * time.Millisecond)
		var tmp [18]byte
		if _, err := syscall.Pread(d.fd, tmp[:], 0); err != nil {
			// fd is stale — device re-enumerated. Reopen.
			return d.reopenAfterReset()
		}
	}
	return nil
}

// reopenAfterReset waits for a re-enumerated device to reappear in sysfs
// with a new address, reopens the device node, and claims interfaces using
// plain CLAIMINTERFACE first to avoid triggering another reset cycle.
func (d *LinuxUSBDevice) reopenAfterReset() error {
	// The old node is gone with the device's address, so releasing its
	// interfaces and closing it are expected to fail.
	_ = d.releaseAllInterfaces()
	_ = syscall.Close(d.fd)
	d.fd = -1

	// Wait for device to reappear with a new devnum (up to 5 seconds).
	var newAddr uint8
	for range 50 {
		time.Sleep(100 * time.Millisecond)
		a, err := readSysfsNumber(d.sysfsDir, "devnum")
		if err == nil && a != 0 && a != d.devAddr {
			newAddr = a
			break
		}
	}
	if newAddr == 0 {
		return fmt.Errorf("device %s did not reappear after port reset", d.Path())
	}

	// Wait a bit for udev to create the device node.
	time.Sleep(200 * time.Millisecond)

	newNode := fmt.Sprintf("/dev/bus/usb/%03d/%03d", d.busNum, newAddr)
	fd, err := syscall.Open(newNode, syscall.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("reopen %s: %w", newNode, err)
	}
	d.fd = fd
	d.devAddr = newAddr

	n, err := syscall.Pread(fd, d.rawDesc[:], 0)
	if err != nil || n < 18 {
		return fmt.Errorf("re-read descriptor from %s: %w", newNode, err)
	}
	d.parseDescriptor()
	if err := d.readConfigDescriptor(); err != nil {
		return err
	}

	if err := d.claimAllInterfaces(true); err != nil {
		return fmt.Errorf("after reopen: %w", err)
	}
	return nil
}

// readSysfsNumber reads a decimal USB device attribute.
func readSysfsNumber(dir, name string) (uint8, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 8)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", name, err)
	}
	return uint8(v), nil
}

// parseDescriptor decodes the 18-byte device descriptor read from the
// device node.
func (d *LinuxUSBDevice) parseDescriptor() {
	b := d.rawDesc[:]
	d.desc = DeviceDescriptor{
		BLength:            b[0],
		BDescriptorType:    b[1],
		BCDUSB:             le16(b[2:4]),
		BDeviceClass:       b[4],
		BDeviceSubClass:    b[5],
		BDeviceProtocol:    b[6],
		BMaxPacketSize0:    b[7],
		IDVendor:           le16(b[8:10]),
		IDProduct:          le16(b[10:12]),
		BCDDevice:          le16(b[12:14]),
		IManufacturer:      b[14],
		IProduct:           b[15],
		ISerialNumber:      b[16],
		BNumConfigurations: b[17],
	}
}

// findSysfsDir locates the device directory by bus and device number.
func (d *LinuxUSBDevice) findSysfsDir() string {
	pattern := fmt.Sprintf("/sys/bus/usb/devices/%d-*", d.busNum)
	matches, err := filepath.Glob(pattern)
	if err == nil {
		for _, dir := range matches {
			if num, err := readSysfsNumber(dir, "devnum"); err == nil && num == d.devAddr {
				return dir
			}
		}
	}
	return fmt.Sprintf("/sys/bus/usb/devices/%d-%d", d.busNum, d.devAddr)
}

// readConfigBytes requires the entire header or descriptor at offset.
func (d *LinuxUSBDevice) readConfigBytes(buf []byte, offset int64) error {
	n, err := syscall.Pread(d.fd, buf, offset)
	if err != nil {
		return fmt.Errorf("read USB configuration: %w", err)
	}
	if n != len(buf) {
		return fmt.Errorf("short USB configuration: read %d of %d bytes", n, len(buf))
	}
	return nil
}

// readConfigDescriptor selects the active configuration before claiming
// any interfaces. usbfs lists configurations in descriptor order.
func (d *LinuxUSBDevice) readConfigDescriptor() error {
	d.configDesc = nil
	d.interfaces = nil
	var active uint8
	if d.desc.BNumConfigurations > 1 {
		value, err := readSysfsNumber(d.sysfsDir, "bConfigurationValue")
		if err != nil {
			return err
		}
		active = value
	}

	var header [9]byte
	offset := int64(len(d.rawDesc))
	for range d.desc.BNumConfigurations {
		if err := d.readConfigBytes(header[:], offset); err != nil {
			return err
		}
		size := int(le16(header[2:4]))
		if header[1] != 2 || header[0] < 9 || size < int(header[0]) {
			return errors.New("invalid USB configuration header")
		}
		if d.desc.BNumConfigurations == 1 || header[5] == active {
			config := make([]byte, size)
			if err := d.readConfigBytes(config, offset); err != nil {
				return err
			}
			return d.parseConfiguration(config)
		}
		offset += int64(size)
	}
	return fmt.Errorf("USB configuration %d not found", active)
}

// parseConfiguration records each bInterfaceNumber once. The count in
// bNumInterfaces does not identify which interfaces usbfs should claim.
func (d *LinuxUSBDevice) parseConfiguration(config []byte) error {
	var seen [256]bool
	numbers := make([]uint8, 0, config[4])
	var first []byte
	for desc := config; len(desc) > 0; {
		length := int(desc[0])
		if length < 2 || length > len(desc) {
			return errors.New("invalid USB descriptor length")
		}
		if desc[1] == 4 && length >= 9 && !seen[desc[2]] {
			if first == nil {
				first = desc[:length]
			}
			seen[desc[2]] = true
			numbers = append(numbers, desc[2])
		}
		desc = desc[length:]
	}
	if len(numbers) != int(config[4]) {
		return fmt.Errorf("found %d USB interfaces, expected %d", len(numbers), config[4])
	}

	d.configDesc = config
	d.interfaces = numbers
	d.composite = (d.rawDesc[4] == 0 && len(numbers) > 1) ||
		(d.rawDesc[4] == 0xEF && d.rawDesc[5] == 2 && d.rawDesc[6] == 1)
	if first != nil {
		// Windows uses the first interface class to match a driver.
		d.desc.BDeviceClass = first[5]
		d.desc.BDeviceSubClass = first[6]
		d.desc.BDeviceProtocol = first[7]
	}
	return nil
}

// Descriptor returns the device descriptor read when the device was
// opened.
func (d *LinuxUSBDevice) Descriptor() DeviceDescriptor {
	return d.desc
}

// Path returns the device's bus and port path, for example "1-4".
func (d *LinuxUSBDevice) Path() string {
	return filepath.Base(d.sysfsDir)
}

// BusAddr returns the USB bus number and device address.
func (d *LinuxUSBDevice) BusAddr() (uint8, uint8) {
	return d.busNum, d.devAddr
}

// IsComposite reports whether the device has several interfaces with
// a per-interface class.
func (d *LinuxUSBDevice) IsComposite() bool {
	return d.composite
}

// DeviceText returns the product name from sysfs, if available.
func (d *LinuxUSBDevice) DeviceText() string {
	data, err := os.ReadFile(filepath.Join(d.sysfsDir, "product"))
	if err == nil {
		return strings.TrimSpace(string(data))
	}
	return ""
}

// deviceIOCTL keeps the argument pointer live until the syscall returns.
func (d *LinuxUSBDevice) deviceIOCTL(request uintptr, arg unsafe.Pointer) syscall.Errno {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd), request, uintptr(arg))
	return errno
}

// DetachKernelDriver tries every interface and reports failures together.
func (d *LinuxUSBDevice) DetachKernelDriver() error {
	var errs []error
	for _, number := range d.interfaces {
		if err := d.detachInterface(number); err != nil {
			errs = append(errs, fmt.Errorf("detach interface %d: %w", number, err))
		}
	}
	return errors.Join(errs...)
}

// detachInterface checks for another usbfs owner before disconnecting.
// ENODATA also covers a driver disappearing between the two requests.
func (d *LinuxUSBDevice) detachInterface(number uint8) error {
	driver := usbdevfsGetDriverReq{Interface: uint32(number)}
	switch errno := d.ioctl(usbdevfsGetDriver, unsafe.Pointer(&driver)); errno {
	case syscall.ENODATA:
		return nil
	case 0:
		if bytes.HasPrefix(driver.Driver[:], []byte("usbfs\x00")) {
			return syscall.EBUSY
		}
	default:
		return fmt.Errorf("get driver: %w", errno)
	}

	req := usbdevfsIoctlReq{Interface: int32(number), Code: usbdevfsDisconnect}
	if errno := d.ioctl(usbdevfsIoctl, unsafe.Pointer(&req)); errno != 0 && errno != syscall.ENODATA {
		return errno
	}
	return nil
}

// claimAllInterfaces records only successful claims for later release.
func (d *LinuxUSBDevice) claimAllInterfaces(afterReset bool) error {
	d.claimed = d.claimed[:0]
	for _, number := range d.interfaces {
		if err := d.claimInterface(number, afterReset); err != nil {
			return fmt.Errorf("claim interface %d: %w", number, err)
		}
		d.claimed = append(d.claimed, number)
	}
	return nil
}

// claimInterface prefers an atomic claim that excludes other usbfs
// owners. After a port reset, try a plain claim first to avoid another
// reset if the driver has not rebound yet.
func (d *LinuxUSBDevice) claimInterface(number uint8, afterReset bool) error {
	ifnum := uint32(number)
	if afterReset {
		switch errno := d.ioctl(usbdevfsClaimInterface, unsafe.Pointer(&ifnum)); errno {
		case 0:
			return nil
		case syscall.EBUSY:
			// A driver may have rebound to this interface.
		default:
			return errno
		}
	}

	req := usbdevfsDisconnectClaimReq{
		Interface: ifnum,
		Flags:     usbdevfsDisconnectClaimExceptDriver,
	}
	copy(req.Driver[:], "usbfs")
	switch errno := d.ioctl(usbdevfsDisconnectClaim, unsafe.Pointer(&req)); errno {
	case 0:
		return nil
	case syscall.ENOTTY:
		// Older kernels need separate detach and claim requests.
	default:
		return errno
	}

	errDetach := d.detachInterface(number)
	if errno := d.ioctl(usbdevfsClaimInterface, unsafe.Pointer(&ifnum)); errno != 0 {
		if errDetach != nil {
			return errors.Join(errno, fmt.Errorf("detach: %w", errDetach))
		}
		return errno
	}
	return nil
}

// releaseAllInterfaces releases every claimed interface and forgets the
// claims, even those whose release failed.
func (d *LinuxUSBDevice) releaseAllInterfaces() error {
	var errs []error
	for _, i := range d.claimed {
		ifnum := uint32(i)
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd),
			uintptr(usbdevfsRelease), uintptr(unsafe.Pointer(&ifnum))); errno != 0 {
			errs = append(errs, fmt.Errorf("release interface %d: %w", i, errno))
		}
	}
	d.claimed = d.claimed[:0]
	return errors.Join(errs...)
}

// SelectConfiguration selects a configuration, or with 0 unconfigures
// the device, and claims the new configuration's interfaces.
func (d *LinuxUSBDevice) SelectConfiguration(bConfigurationValue uint8) error {
	// If the requested config is already active, skip SETCONFIGURATION.
	// The ioctl causes a port reset on USB 3.0 devices, which re-enumerates
	// the device with a new address and invalidates our file descriptor.
	activeConfig := uint8(0)
	if len(d.configDesc) >= 6 {
		activeConfig = d.configDesc[5] // bConfigurationValue
	}
	if bConfigurationValue != 0 && bConfigurationValue == activeConfig {
		return nil
	}

	// A release that failed shows in SETCONFIGURATION's result below.
	_ = d.releaseAllInterfaces()

	val := int32(bConfigurationValue)
	if bConfigurationValue == 0 {
		val = -1 // unconfigure
	}
	if errno := d.ioctl(usbdevfsSetConfig, unsafe.Pointer(&val)); errno != 0 {
		return fmt.Errorf("set configuration %d: %w", bConfigurationValue, errno)
	}
	if bConfigurationValue == 0 {
		d.configDesc = nil
		d.interfaces = nil
		return nil
	}

	if err := d.readConfigDescriptor(); err != nil {
		return err
	}
	return d.claimAllInterfaces(false)
}

// SelectInterface selects an alternate setting of an interface.
func (d *LinuxUSBDevice) SelectInterface(interfaceNumber, alternateSetting uint8) error {
	req := usbdevfsSetInterfaceReq{
		Interface:  uint32(interfaceNumber),
		AltSetting: uint32(alternateSetting),
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd),
		uintptr(usbdevfsSetInterface), uintptr(unsafe.Pointer(&req)))
	if errno != 0 {
		return fmt.Errorf("set interface %d/%d: %w", interfaceNumber, alternateSetting, errno)
	}
	return nil
}

// ControlTransfer runs a synchronous control transfer of at most
// 65535 bytes, the most wLength can give.
func (d *LinuxUSBDevice) ControlTransfer(bmRequestType, bRequest uint8, wValue, wIndex uint16, data []byte, timeout uint32) (int, uint32) {
	length := uint64(len(data))
	if length > math.MaxUint16 {
		return -1, usbdStatusInvalidParameter
	}
	ctrl := usbdevfsCtrlTransfer{
		BRequestType: bmRequestType,
		BRequest:     bRequest,
		WValue:       wValue,
		WIndex:       wIndex,
		WLength:      uint16(length),
		Timeout:      timeout,
	}
	if len(data) > 0 {
		ctrl.Data = uintptr(unsafe.Pointer(&data[0]))
	}

	r, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd),
		uintptr(usbdevfsControl), uintptr(unsafe.Pointer(&ctrl)))
	if errno != 0 {
		return -1, errnoToUSBDStatus(errno)
	}
	return int(r), usbdStatusSuccess
}

// BulkOrInterruptTransfer runs a synchronous bulk or interrupt transfer
// whose length fits the request's 32-bit field.
func (d *LinuxUSBDevice) BulkOrInterruptTransfer(endpointAddr uint8, data []byte, timeout uint32) (int, uint32) {
	length := uint64(len(data))
	if length > math.MaxUint32 {
		return -1, usbdStatusInvalidParameter
	}
	bulk := usbdevfsBulkTransfer{
		Ep:      uint32(endpointAddr),
		Len:     uint32(length),
		Timeout: timeout,
	}
	if len(data) > 0 {
		bulk.Data = uintptr(unsafe.Pointer(&data[0]))
	}

	r, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd),
		uintptr(usbdevfsBulk), uintptr(unsafe.Pointer(&bulk)))
	if errno != 0 {
		return -1, errnoToUSBDStatus(errno)
	}
	return int(r), usbdStatusSuccess
}

// IsochTransfer reports every packet as not supported: isochronous
// transfers through usbdevfs would need USBDEVFS_SUBMITURB and REAPURB.
func (d *LinuxUSBDevice) IsochTransfer(_ uint8, _, _ uint32, packets []IsochPacket, _ []byte, _ uint32) ([]IsochPacketResult, []byte, uint32) {
	results := make([]IsochPacketResult, len(packets))
	for i, p := range packets {
		results[i] = IsochPacketResult{Offset: p.Offset, Status: usbdStatusNotSupported}
	}
	return results, nil, usbdStatusNotSupported
}

// ClearHalt clears a halt or stall on an endpoint.
func (d *LinuxUSBDevice) ClearHalt(endpointAddr uint8) error {
	ep := uint32(endpointAddr)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(d.fd),
		uintptr(usbdevfsClearHalt), uintptr(unsafe.Pointer(&ep)))
	if errno != 0 {
		return fmt.Errorf("clear halt endpoint %02x: %w", endpointAddr, errno)
	}
	return nil
}

// CancelTransfer does nothing: usbdevfs cancels with USBDEVFS_DISCARDURB
// and a submitted URB, and every transfer here is synchronous.
func (d *LinuxUSBDevice) CancelTransfer(uint32) {}

// GetActiveConfig returns the active configuration in the MS USB
// format, or nil when the device has none.
func (d *LinuxUSBDevice) GetActiveConfig() *MSUSBConfig {
	if len(d.configDesc) < 9 {
		return nil
	}
	return d.buildMSUSBConfig()
}

// CompleteConfig fills the server's configuration with the active
// configuration's handles and pipe details, and returns it.
func (d *LinuxUSBDevice) CompleteConfig(cfg *MSUSBConfig) *MSUSBConfig {
	active := d.buildMSUSBConfig()
	if active == nil {
		return cfg
	}

	cfg.ConfigurationHandle = active.ConfigurationHandle
	for _, mi := range cfg.Interfaces {
		if ai := findInterface(active, mi.InterfaceNumber); ai != nil {
			copyActiveInterface(mi, ai)
		}
	}
	return cfg
}

// copyActiveInterface copies the handle and class of the active
// interface ai into mi, and its pipe details into as many of mi's pipes
// as both have. The server's transfer sizes and flags stay.
func copyActiveInterface(mi, ai *MSUSBInterface) {
	mi.InterfaceHandle = ai.InterfaceHandle
	mi.BInterfaceClass = ai.BInterfaceClass
	mi.BInterfaceSubClass = ai.BInterfaceSubClass
	mi.BInterfaceProtocol = ai.BInterfaceProtocol
	for j := range min(len(ai.Pipes), len(mi.Pipes)) {
		p, active := mi.Pipes[j], ai.Pipes[j]
		p.MaximumPacketSize = active.MaximumPacketSize
		p.PipeHandle = active.PipeHandle
		p.BEndpointAddress = active.BEndpointAddress
		p.BInterval = active.BInterval
		p.PipeType = active.PipeType
	}
}

// Close releases the device's interfaces and closes its node. A device
// already unplugged fails both, which leaves nothing more to do.
func (d *LinuxUSBDevice) Close() {
	_ = d.releaseAllInterfaces()
	_ = syscall.Close(d.fd)
}

// buildMSUSBConfig parses the raw config descriptor into MSUSBConfig format.
func (d *LinuxUSBDevice) buildMSUSBConfig() *MSUSBConfig {
	if len(d.configDesc) < 9 {
		return nil
	}
	bConfigValue := d.configDesc[5]
	cfg := &MSUSBConfig{
		WTotalLength:        le16(d.configDesc[2:4]),
		BConfigurationValue: bConfigValue,
		ConfigurationHandle: uint32(bConfigValue) | uint32(d.devAddr)<<16 | uint32(d.busNum)<<24,
	}
	ifaces := d.parseInterfaces()
	cfg.Interfaces = make([]*MSUSBInterface, 0, len(d.interfaces))
	for _, number := range d.interfaces {
		if iface, ok := ifaces[number]; ok {
			cfg.Interfaces = append(cfg.Interfaces, iface)
			cfg.NumInterfaces++
		}
	}
	return cfg
}

// parseInterfaces reads the interface and endpoint descriptors of the
// active configuration. It keeps alternate setting 0 of each interface:
// higher settings (e.g. UAS alt 1) would overwrite the BOT alt 0 that the
// server actually uses. An interface keeps at most maxPipes pipes.
func (d *LinuxUSBDevice) parseInterfaces() map[uint8]*MSUSBInterface {
	ifaces := make(map[uint8]*MSUSBInterface)
	var current *MSUSBInterface
	for off := 0; off+2 <= len(d.configDesc); {
		bLength := int(d.configDesc[off])
		if bLength < 2 || off+bLength > len(d.configDesc) {
			break
		}
		current = d.addDescriptor(d.configDesc[off:off+bLength], current, ifaces)
		off += bLength
	}
	for _, iface := range ifaces {
		// At most maxPipes pipes, so the mask changes nothing; it only
		// shows that the count fits 16 bits.
		iface.Length = interfaceResultSize + pipeResultSize*uint16(len(iface.Pipes)&maxPipes)
	}
	return ifaces
}

// addDescriptor adds an INTERFACE descriptor to ifaces, or an ENDPOINT
// descriptor to the current interface, and returns the interface that
// later endpoints belong to.
func (d *LinuxUSBDevice) addDescriptor(desc []byte, current *MSUSBInterface, ifaces map[uint8]*MSUSBInterface) *MSUSBInterface {
	switch desc[1] {
	case 0x04: // INTERFACE descriptor
		iface := d.interfaceFrom(desc)
		if iface == nil {
			return current
		}
		if iface.AlternateSetting == 0 {
			ifaces[iface.InterfaceNumber] = iface
		}
		return iface
	case 0x05: // ENDPOINT descriptor
		if len(desc) >= 7 && current != nil && len(current.Pipes) < maxPipes {
			current.Pipes = append(current.Pipes, d.pipeFrom(desc))
		}
	}
	return current
}

// interfaceFrom returns the interface an INTERFACE descriptor describes,
// or nil for one shorter than 9 bytes.
func (d *LinuxUSBDevice) interfaceFrom(desc []byte) *MSUSBInterface {
	if len(desc) < 9 {
		return nil
	}
	ifNum, altSetting, numEndpoints := desc[2], desc[3], desc[4]
	return &MSUSBInterface{
		InterfaceNumber:       ifNum,
		AlternateSetting:      altSetting,
		NumberOfPipesExpected: uint16(numEndpoints),
		NumberOfPipes:         uint32(numEndpoints),
		BInterfaceClass:       desc[5],
		BInterfaceSubClass:    desc[6],
		BInterfaceProtocol:    desc[7],
		InterfaceHandle:       uint32(ifNum) | uint32(altSetting)<<8 | uint32(d.devAddr)<<16 | uint32(d.busNum)<<24,
	}
}

// pipeFrom returns the pipe an ENDPOINT descriptor describes. For
// isochronous and interrupt endpoints the packet size counts every
// transaction of a high-bandwidth microframe.
func (d *LinuxUSBDevice) pipeFrom(desc []byte) *MSUSBPipe {
	epAddr, bmAttributes := desc[2], desc[3]
	wMaxPacketSize := le16(desc[4:6])
	maxPacket := wMaxPacketSize & 0x07FF
	pipeType := bmAttributes & 0x03
	if pipeType == 0x01 || pipeType == 0x03 { // isochronous or interrupt
		maxPacket *= 1 + ((wMaxPacketSize >> 11) & 3)
	}
	return &MSUSBPipe{
		MaximumPacketSize:   maxPacket,
		MaximumTransferSize: maxBulkTransfer,
		PipeHandle:          uint32(epAddr) | uint32(d.devAddr)<<16 | uint32(d.busNum)<<24,
		BEndpointAddress:    epAddr,
		BInterval:           desc[6],
		PipeType:            pipeType,
	}
}

// le16 reads a little-endian 16-bit value.
func le16(b []byte) uint16 {
	return uint16(b[0]) | uint16(b[1])<<8
}

// errnoToUSBDStatus maps a usbdevfs error to the closest USBD status:
// a stall, a timeout, a device that is gone, or a failed request.
func errnoToUSBDStatus(errno syscall.Errno) uint32 {
	switch errno {
	case syscall.EPIPE:
		return usbdStatusStallPID
	case syscall.ETIMEDOUT:
		return 0xC0006000 // USBD_STATUS_TIMEOUT
	case syscall.ENODEV, syscall.ENXIO:
		return 0xC0007000 // USBD_STATUS_DEVICE_GONE
	default:
		return usbdStatusRequestFailed
	}
}

// OpenUSBDeviceByAddr opens a USB device by bus number and device address.
func OpenUSBDeviceByAddr(busNum, devAddr uint8) (USBDevice, error) {
	return OpenLinuxUSBDevice(busNum, devAddr)
}

// OpenUSBDevicesByVIDPID returns all USB devices matching the given
// VID/PID filter.
func OpenUSBDevicesByVIDPID(vid, pid uint16) ([]USBDevice, error) {
	devs, err := EnumerateUSBDevices(vid, pid)
	if err != nil {
		return nil, err
	}
	result := make([]USBDevice, len(devs))
	for i, d := range devs {
		result[i] = d
	}
	return result, nil
}

// EnumerateUSBDevices returns all USB devices matching the given VID/PID
// filter. Pass vid=0 and pid=0 to match all devices.
func EnumerateUSBDevices(vid, pid uint16) ([]*LinuxUSBDevice, error) {
	entries, err := os.ReadDir("/sys/bus/usb/devices")
	if err != nil {
		return nil, err
	}

	var devices []*LinuxUSBDevice
	for _, e := range entries {
		name := e.Name()
		// Only match root devices (e.g. "1-2", "2-1.3"): they have a
		// hyphen (bus-port format), ports and endpoints a colon.
		if strings.Contains(name, ":") || !strings.Contains(name, "-") {
			continue
		}
		dir := filepath.Join("/sys/bus/usb/devices", name)
		busNum, devNum, ok := readSysfsBusAddr(dir)
		if !ok || !matchesVIDPID(dir, vid, pid) {
			continue
		}
		dev, err := OpenLinuxUSBDevice(busNum, devNum)
		if err != nil {
			continue
		}
		devices = append(devices, dev)
	}

	if len(devices) == 0 {
		return nil, errors.New("no matching USB devices found")
	}
	return devices, nil
}

// matchesVIDPID reports whether the device in dir has the vendor and
// product IDs asked for; a zero ID matches any.
func matchesVIDPID(dir string, vid, pid uint16) bool {
	if vid == 0 && pid == 0 {
		return true
	}
	devVID, devPID, ok := readSysfsVIDPID(dir)
	return ok && (vid == 0 || devVID == vid) && (pid == 0 || devPID == pid)
}
