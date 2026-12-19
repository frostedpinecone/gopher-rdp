package urbdrc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// TestDetachKernelDriverErrors uses an invalid descriptor so no USB
// hardware is involved. Both interfaces should still be attempted.
func TestDetachKernelDriverErrors(t *testing.T) {
	dev := LinuxUSBDevice{fd: -1, interfaces: []uint8{0, 1}}
	dev.ioctl = dev.deviceIOCTL
	err := dev.DetachKernelDriver()
	if !errors.Is(err, syscall.EBADF) {
		t.Fatalf("detach error = %v, want bad file descriptor", err)
	}
	for _, iface := range []string{"interface 0", "interface 1"} {
		if !strings.Contains(err.Error(), iface) {
			t.Errorf("missing failure for %s in %v", iface, err)
		}
	}
}

// These values come from linux/usbdevice_fs.h and are independent of
// the request constants and field order in the implementation.
const (
	setConfig   = 0x80045505
	getDriver   = 0x41045508
	plainClaim  = 0x8004550F
	atomicClaim = 0x8108551B
)

// disconnectRequest returns USBDEVFS_IOCTL for the native word size.
func disconnectRequest() uintptr {
	if strconv.IntSize == 32 {
		return 0xC00C5512
	}
	return 0xC0105512
}

// usbCall describes one expected ioctl and the kernel's response.
type usbCall struct {
	request uintptr
	number  uint8
	driver  string
	errno   syscall.Errno
}

// scriptedUSB checks the exact sequence and raw arguments without a
// device node. An invalid fd also keeps stray syscalls off real devices.
func scriptedUSB(t *testing.T, calls ...usbCall) *LinuxUSBDevice {
	t.Helper()
	dev := &LinuxUSBDevice{fd: -1}
	dev.ioctl = func(request uintptr, arg unsafe.Pointer) syscall.Errno {
		t.Helper()
		if len(calls) == 0 {
			t.Fatalf("unexpected ioctl %#x", request)
		}
		call := calls[0]
		calls = calls[1:]
		if request != call.request {
			t.Fatalf("ioctl = %#x, want %#x", request, call.request)
		}
		call.checkArgument(t, arg)
		return call.errno
	}
	t.Cleanup(func() {
		if len(calls) != 0 {
			t.Errorf("missing %d calls starting at %#x", len(calls), calls[0].request)
		}
	})
	return dev
}

// checkArgument reads the native layout at the syscall boundary. Use
// the Go type only to bound the read, then compare against the C layout.
func (call usbCall) checkArgument(t *testing.T, arg unsafe.Pointer) {
	t.Helper()
	var size uintptr
	switch call.request {
	case getDriver:
		size = unsafe.Sizeof(usbdevfsGetDriverReq{})
	case disconnectRequest():
		size = unsafe.Sizeof(usbdevfsIoctlReq{})
	case atomicClaim:
		size = unsafe.Sizeof(usbdevfsDisconnectClaimReq{})
	case plainClaim, setConfig:
		size = unsafe.Sizeof(uint32(0))
	default:
		t.Fatalf("unknown ioctl %#x", call.request)
	}
	got := unsafe.Slice((*byte)(arg), size)
	want := make([]byte, (call.request>>16)&0x3fff)
	binary.NativeEndian.PutUint32(want, uint32(call.number))
	switch call.request {
	case setConfig:
		if call.number == 0 {
			binary.NativeEndian.PutUint32(want, 0xFFFFFFFF)
		}
	case disconnectRequest():
		binary.NativeEndian.PutUint32(want[4:], 0x5516)
	case atomicClaim:
		binary.NativeEndian.PutUint32(want[4:], 2)
		copy(want[8:], "usbfs")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ioctl %#x argument = %x, want %x", call.request, got, want)
	}
	if call.request == getDriver {
		copy(got[4:], call.driver)
	}
}

// usbDescriptors supplies the device node and sysfs data from a
// private directory. Each argument contains one configuration.
func usbDescriptors(t *testing.T, dev *LinuxUSBDevice, configs ...[]byte) *os.File {
	t.Helper()
	dev.sysfsDir = t.TempDir()
	file, err := os.CreateTemp(dev.sysfsDir, "descriptors")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	offset := int64(len(dev.rawDesc))
	for _, cfg := range configs {
		dev.rawDesc[17]++
		if _, err := file.WriteAt(cfg, offset); err != nil {
			t.Fatal(err)
		}
		offset += int64(len(cfg))
	}
	dev.parseDescriptor()
	dev.fd = int(file.Fd())
	return file
}

// TestUSBInterfaceNumbers verifies that alternate settings do not
// produce duplicate claims and that the server sees the same numbers.
func TestUSBInterfaceNumbers(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{atomicClaim, 2, "", 0},
		usbCall{atomicClaim, 5, "", 0},
	)
	config := []byte{
		9, 2, 36, 0, 2, 1, 0, 0x80, 50,
		9, 4, 2, 0, 0, 14, 1, 0, 0,
		9, 4, 2, 1, 0, 14, 1, 0, 0,
		9, 4, 5, 0, 0, 14, 2, 0, 0,
	}
	file := usbDescriptors(t, dev, config)
	if err := dev.readConfigDescriptor(); err != nil {
		t.Fatal(err)
	}
	if err := dev.claimAllInterfaces(false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dev.claimed, []uint8{2, 5}) {
		t.Fatalf("claimed = %v, want [2 5]", dev.claimed)
	}
	cfg := dev.GetActiveConfig()
	if cfg == nil || len(cfg.Interfaces) != 2 || cfg.Interfaces[0].InterfaceNumber != 2 ||
		cfg.Interfaces[0].AlternateSetting != 0 || cfg.Interfaces[1].InterfaceNumber != 5 {
		t.Fatalf("active config = %+v, want interfaces 2 and 5 at setting 0", cfg)
	}

	// A second, incomplete read must leave no stale interface IDs.
	if err := file.Truncate(18 + 27); err != nil {
		t.Fatal(err)
	}
	if err := dev.readConfigDescriptor(); err == nil || !strings.Contains(err.Error(), "short USB configuration") ||
		len(dev.interfaces) != 0 || dev.GetActiveConfig() != nil {
		t.Fatalf("truncated read returned %v with interfaces %v", err, dev.interfaces)
	}
}

// TestUSBActiveConfiguration selects the interface from the active
// configuration and verifies that unconfiguring causes no new claims.
func TestUSBActiveConfiguration(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{getDriver, 6, "uvcvideo", 0},
		usbCall{disconnectRequest(), 6, "", 0},
		usbCall{setConfig, 0, "", 0},
	)
	usbDescriptors(t, dev,
		[]byte{9, 2, 18, 0, 1, 1, 0, 0x80, 50, 9, 4, 0, 0, 0, 8, 6, 80, 0},
		[]byte{9, 2, 18, 0, 1, 7, 0, 0x80, 50, 9, 4, 6, 0, 0, 14, 1, 0, 0},
	)
	if err := dev.readConfigDescriptor(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing active configuration returned %v", err)
	}
	if err := os.WriteFile(filepath.Join(dev.sysfsDir, "bConfigurationValue"), []byte("7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dev.readConfigDescriptor(); err != nil {
		t.Fatal(err)
	}
	if err := dev.DetachKernelDriver(); err != nil {
		t.Fatal(err)
	}
	if err := dev.SelectConfiguration(0); err != nil {
		t.Fatal(err)
	}
	if dev.GetActiveConfig() != nil || len(dev.interfaces) != 0 {
		t.Fatalf("unconfigured device still has interfaces %v", dev.interfaces)
	}
}

// TestDetachKernelDriver checks the wrapped request, missing drivers,
// and the case where a driver unbinds between lookup and disconnect.
func TestDetachKernelDriver(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{getDriver, 2, "uvcvideo", 0},
		usbCall{disconnectRequest(), 2, "", 0},
		usbCall{getDriver, 4, "", syscall.ENODATA},
		usbCall{getDriver, 7, "snd-usb-audio", 0},
		usbCall{disconnectRequest(), 7, "", syscall.ENODATA},
	)
	dev.interfaces = []uint8{2, 4, 7}
	if err := dev.DetachKernelDriver(); err != nil {
		t.Fatal(err)
	}
}

// TestDetachKernelDriverOwnership checks that usbfs claims and unknown
// owners are left alone, with an error for each affected interface.
func TestDetachKernelDriverOwnership(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{getDriver, 3, "usbfs", 0},
		usbCall{getDriver, 9, "", syscall.EACCES},
	)
	dev.interfaces = []uint8{3, 9}
	err := dev.DetachKernelDriver()
	if !errors.Is(err, syscall.EBUSY) || !errors.Is(err, syscall.EACCES) {
		t.Fatalf("detach error = %v, want busy and permission denied", err)
	}
}

// TestUSBClaimFallback exercises kernels without DISCONNECT_CLAIM.
func TestUSBClaimFallback(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{atomicClaim, 2, "", syscall.ENOTTY},
		usbCall{getDriver, 2, "uvcvideo", 0},
		usbCall{disconnectRequest(), 2, "", 0},
		usbCall{plainClaim, 2, "", 0},
		usbCall{atomicClaim, 4, "", syscall.ENOTTY},
		usbCall{getDriver, 4, "", syscall.ENODATA},
		usbCall{plainClaim, 4, "", 0},
		usbCall{atomicClaim, 5, "", syscall.ENOTTY},
		usbCall{getDriver, 5, "snd-usb-audio", 0},
		usbCall{disconnectRequest(), 5, "", syscall.EPERM},
		usbCall{plainClaim, 5, "", 0},
		usbCall{atomicClaim, 7, "", syscall.ENOTTY},
		usbCall{getDriver, 7, "usbhid", 0},
		usbCall{disconnectRequest(), 7, "", syscall.EACCES},
		usbCall{plainClaim, 7, "", syscall.EBUSY},
	)
	dev.interfaces = []uint8{2, 4, 5, 7}
	err := dev.claimAllInterfaces(false)
	if !errors.Is(err, syscall.EACCES) || !errors.Is(err, syscall.EBUSY) ||
		errors.Is(err, syscall.EPERM) || !strings.Contains(err.Error(), "interface 7") {
		t.Fatalf("claim error = %v, want only interface 7 detach and claim errors", err)
	}
	if !slices.Equal(dev.claimed, []uint8{2, 4, 5}) {
		t.Fatalf("claimed = %v, want [2 4 5]", dev.claimed)
	}
}

// TestUSBClaimFailure checks that an atomic refusal ends the attempt
// before any separate disconnect or claim can run.
func TestUSBClaimFailure(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EBUSY, syscall.EACCES, syscall.ENODEV} {
		t.Run(errno.Error(), func(t *testing.T) {
			dev := scriptedUSB(t,
				usbCall{atomicClaim, 3, "", 0},
				usbCall{atomicClaim, 8, "", errno},
			)
			dev.interfaces = []uint8{3, 8, 9}
			err := dev.claimAllInterfaces(false)
			if !errors.Is(err, errno) || !slices.Equal(dev.claimed, []uint8{3}) {
				t.Fatalf("claim returned %v with %v, want %v with [3]", err, dev.claimed, errno)
			}
		})
	}
}

// TestUSBClaimAfterReset checks that only a busy interface needs the
// atomic retry after a port reset.
func TestUSBClaimAfterReset(t *testing.T) {
	dev := scriptedUSB(t,
		usbCall{plainClaim, 1, "", 0},
		usbCall{plainClaim, 3, "", syscall.EBUSY},
		usbCall{atomicClaim, 3, "", 0},
		usbCall{plainClaim, 4, "", syscall.ENODEV},
	)
	dev.interfaces = []uint8{1, 3, 4}
	err := dev.claimAllInterfaces(true)
	if !errors.Is(err, syscall.ENODEV) || !slices.Equal(dev.claimed, []uint8{1, 3}) {
		t.Fatalf("claim returned %v with %v, want device gone with [1 3]", err, dev.claimed)
	}
}

// TestBuildMSUSBConfig checks the configuration built from the active
// descriptor: interfaces in the claimed order at alternate setting 0,
// endpoints of other settings and before any interface ignored, the
// high-bandwidth packet size of an isochronous endpoint, and handles
// that carry the bus and address.
func TestBuildMSUSBConfig(t *testing.T) {
	config := []byte{
		9, 2, 0x40, 0, 2, 1, 0, 0x80, 50,
		7, 5, 0x84, 2, 0, 2, 0, // an endpoint before any interface
		9, 4, 0, 0, 2, 8, 6, 80, 0,
		7, 5, 0x81, 2, 0, 2, 0,
		7, 5, 0x02, 2, 0, 2, 0,
		9, 4, 0, 1, 1, 8, 6, 98, 0,
		7, 5, 0x85, 2, 0, 4, 0, // alternate setting 1
		9, 4, 1, 0, 1, 1, 2, 0, 0,
		7, 5, 0x83, 1, 0x80, 0x08, 4, // isochronous, two transactions of 128
		1, // too short: ends the descriptors
	}
	dev := &LinuxUSBDevice{busNum: 3, devAddr: 9, configDesc: config, interfaces: []uint8{1, 0}}
	handle := func(low uint32) uint32 { return low | 9<<16 | 3<<24 }
	pipe := func(ep uint8, maxPacket uint16, pipeType, interval uint8) *MSUSBPipe {
		return &MSUSBPipe{MaximumPacketSize: maxPacket, MaximumTransferSize: 0x400000, PipeHandle: handle(uint32(ep)),
			BEndpointAddress: ep, BInterval: interval, PipeType: pipeType}
	}
	want := &MSUSBConfig{
		WTotalLength: 0x40, BConfigurationValue: 1, ConfigurationHandle: handle(1), NumInterfaces: 2,
		Interfaces: []*MSUSBInterface{
			{Length: 36, NumberOfPipesExpected: 1, InterfaceNumber: 1, NumberOfPipes: 1, InterfaceHandle: handle(1),
				BInterfaceClass: 1, BInterfaceSubClass: 2, Pipes: []*MSUSBPipe{pipe(0x83, 256, 1, 4)}},
			{Length: 56, NumberOfPipesExpected: 2, NumberOfPipes: 2, InterfaceHandle: handle(0),
				BInterfaceClass: 8, BInterfaceSubClass: 6, BInterfaceProtocol: 80,
				Pipes: []*MSUSBPipe{pipe(0x81, 512, 2, 0), pipe(0x02, 512, 2, 0)}},
		},
	}
	got := dev.buildMSUSBConfig()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %s\nwant %s", describeConfig(got), describeConfig(want))
	}
}

// describeConfig formats a configuration with its interfaces and pipes.
func describeConfig(cfg *MSUSBConfig) string {
	if cfg == nil {
		return "nil"
	}
	s := fmt.Sprintf("%+v", *cfg)
	for _, iface := range cfg.Interfaces {
		s += fmt.Sprintf("\n  %+v", *iface)
		for _, p := range iface.Pipes {
			s += fmt.Sprintf("\n    %+v", *p)
		}
	}
	return s
}

// TestBuildMSUSBConfigPipeLimit checks that an interface keeps at most
// 255 pipes, the most bNumEndpoints can count, however many endpoint
// descriptors the device lists.
func TestBuildMSUSBConfigPipeLimit(t *testing.T) {
	config := make([]byte, 0, 18+300*7)
	config = append(config, 9, 2, 0, 0, 1, 1, 0, 0x80, 50, 9, 4, 0, 0, 255, 8, 6, 80, 0)
	for i := range 300 {
		config = append(config, 7, 5, byte(i), 2, 0, 2, 0)
	}
	dev := &LinuxUSBDevice{configDesc: config, interfaces: []uint8{0}}
	cfg := dev.buildMSUSBConfig()
	if cfg == nil || len(cfg.Interfaces) != 1 || len(cfg.Interfaces[0].Pipes) != 255 {
		t.Fatalf("config %s", describeConfig(cfg))
	}
	if got := WriteMSUSBInterfaceResult(cfg.Interfaces[0]); len(got) != 16+255*20 {
		t.Fatalf("interface result of %d bytes", len(got))
	}
}

// TestCompleteConfig checks that the server's configuration gets the
// active configuration's handle, and each known interface its handle,
// class and pipe details for the pipes both have.
func TestCompleteConfig(t *testing.T) {
	config := []byte{
		9, 2, 0x20, 0, 1, 1, 0, 0x80, 50,
		9, 4, 0, 0, 2, 8, 6, 80, 0,
		7, 5, 0x81, 2, 0, 2, 0,
		7, 5, 0x02, 2, 0, 2, 0,
	}
	dev := &LinuxUSBDevice{busNum: 3, devAddr: 9, configDesc: config, interfaces: []uint8{0}}
	pipes := func(n int) []*MSUSBPipe {
		p := make([]*MSUSBPipe, n)
		for i := range p {
			p[i] = &MSUSBPipe{MaximumTransferSize: 0x1000, PipeFlags: 7}
		}
		return p
	}
	cfg := &MSUSBConfig{Interfaces: []*MSUSBInterface{
		{InterfaceNumber: 0, Pipes: pipes(3)},
		{InterfaceNumber: 7, InterfaceHandle: 0x77, Pipes: pipes(1)},
	}}
	got := dev.CompleteConfig(cfg)
	known, unknown := got.Interfaces[0], got.Interfaces[1]
	if got != cfg || got.ConfigurationHandle != 1|9<<16|3<<24 || known.InterfaceHandle != 9<<16|3<<24 ||
		known.BInterfaceClass != 8 || known.BInterfaceSubClass != 6 || known.BInterfaceProtocol != 80 {
		t.Fatalf("config %s", describeConfig(got))
	}
	first := MSUSBPipe{MaximumPacketSize: 512, MaximumTransferSize: 0x1000, PipeFlags: 7, PipeHandle: 0x81 | 9<<16 | 3<<24,
		BEndpointAddress: 0x81, PipeType: 2}
	if *known.Pipes[0] != first || known.Pipes[1].BEndpointAddress != 0x02 ||
		*known.Pipes[2] != (MSUSBPipe{MaximumTransferSize: 0x1000, PipeFlags: 7}) {
		t.Fatalf("pipes %s", describeConfig(got))
	}
	if unknown.InterfaceHandle != 0x77 || *unknown.Pipes[0] != (MSUSBPipe{MaximumTransferSize: 0x1000, PipeFlags: 7}) {
		t.Fatalf("unknown interface changed: %s", describeConfig(got))
	}
}
