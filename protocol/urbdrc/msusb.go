package urbdrc

import (
	"encoding/binary"
	"fmt"
	"math"
)

// maxPipes is the most pipes an interface can have: USB counts an
// interface's endpoints in the 8-bit bNumEndpoints.
const maxPipes = 255

// Wire sizes of the interface and pipe structures (MS-RDPEUSB 2.2.9.1.2
// and 2.2.10.3).
const (
	// interfaceInfoSize is a TS_USBD_INTERFACE_INFORMATION without its pipes.
	interfaceInfoSize = 12
	// pipeInfoSize is a TS_USBD_PIPE_INFORMATION.
	pipeInfoSize = 12
	// interfaceResultSize is a TS_USBD_INTERFACE_INFORMATION_RESULT
	// without its pipes.
	interfaceResultSize = 16
	// pipeResultSize is a TS_USBD_PIPE_INFORMATION_RESULT.
	pipeResultSize = 20
)

// MSUSBConfig represents a Windows USB configuration descriptor
// (MS-RDPEUSB 2.2.10).
type MSUSBConfig struct {
	WTotalLength        uint16
	BConfigurationValue uint8
	ConfigurationHandle uint32
	NumInterfaces       uint32
	Interfaces          []*MSUSBInterface
}

// MSUSBInterface represents a Windows USB interface descriptor.
type MSUSBInterface struct {
	Length                uint16
	NumberOfPipesExpected uint16
	InterfaceNumber       uint8
	AlternateSetting      uint8
	NumberOfPipes         uint32
	InterfaceHandle       uint32
	BInterfaceClass       uint8
	BInterfaceSubClass    uint8
	BInterfaceProtocol    uint8
	Pipes                 []*MSUSBPipe
}

// MSUSBPipe represents a Windows USB pipe descriptor.
type MSUSBPipe struct {
	MaximumPacketSize   uint16
	MaximumTransferSize uint32
	PipeFlags           uint32
	PipeHandle          uint32
	BEndpointAddress    uint8
	BInterval           uint8
	PipeType            uint8
}

// ReadMSUSBConfig reads a MS USB configuration descriptor from wire format.
// This is the format used in TS_URB_SELECT_CONFIGURATION_RESULT.
// Every interface takes at least 12 bytes, so a count the data cannot
// hold is refused before space is reserved for it.
func ReadMSUSBConfig(data []byte, numInterfaces uint32) (*MSUSBConfig, int) {
	if uint64(numInterfaces) > uint64(len(data)/interfaceInfoSize) {
		return nil, 0
	}
	cfg := &MSUSBConfig{NumInterfaces: numInterfaces, Interfaces: make([]*MSUSBInterface, 0, numInterfaces)}
	off := 0
	for range numInterfaces {
		iface, n := readMSUSBInterface(data[off:])
		if iface == nil {
			return nil, 0
		}
		cfg.Interfaces = append(cfg.Interfaces, iface)
		off += n
	}

	// Configuration descriptor header: Length(1) + Type(1) + wTotalLength(2) + skip(1) + bConfigurationValue(1)
	if len(data[off:]) < 6 {
		return nil, 0
	}
	lenByte := data[off]
	typeByte := data[off+1]
	if lenByte != 0x09 || typeByte != 0x02 {
		return nil, 0
	}
	cfg.WTotalLength = binary.LittleEndian.Uint16(data[off+2 : off+4])
	// skip bNumInterfaces at off+4
	cfg.BConfigurationValue = data[off+5]
	off += 6

	return cfg, off
}

// WriteMSUSBConfig writes a MS USB configuration descriptor to wire
// format. Check its size with configResultSize first.
func WriteMSUSBConfig(cfg *MSUSBConfig) []byte {
	buf := make([]byte, configResultSize(cfg))
	off := 0
	binary.LittleEndian.PutUint32(buf[off:], cfg.ConfigurationHandle)
	off += 4
	binary.LittleEndian.PutUint32(buf[off:], cfg.NumInterfaces)
	off += 4

	for _, iface := range cfg.Interfaces {
		n := writeMSUSBInterface(buf[off:], iface)
		off += n
	}
	return buf[:off]
}

// configFits reports whether cfg can be written into a
// TS_URB_SELECT_CONFIGURATION_RESULT: no interface has more than maxPipes
// pipes, and the result fits its 16-bit size.
func configFits(cfg *MSUSBConfig) bool {
	for _, iface := range cfg.Interfaces {
		if len(iface.Pipes) > maxPipes {
			return false
		}
	}
	return 8+configResultSize(cfg) <= math.MaxUint16
}

// configResultSize is the size of cfg in a
// TS_URB_SELECT_CONFIGURATION_RESULT: ConfigurationHandle and
// NumInterfaces, then each interface's result.
func configResultSize(cfg *MSUSBConfig) int {
	size := 8
	for _, iface := range cfg.Interfaces {
		size += msusbInterfaceWriteSize(iface)
	}
	return size
}

// readMSUSBInterface reads a TS_USBD_INTERFACE_INFORMATION and its pipes
// and returns the bytes it used. It refuses more than maxPipes pipes and
// pipes past the data.
func readMSUSBInterface(data []byte) (*MSUSBInterface, int) {
	if len(data) < interfaceInfoSize {
		return nil, 0
	}
	iface := &MSUSBInterface{}
	iface.Length = binary.LittleEndian.Uint16(data[0:2])
	iface.NumberOfPipesExpected = binary.LittleEndian.Uint16(data[2:4])
	iface.InterfaceNumber = data[4]
	iface.AlternateSetting = data[5]
	// 2 bytes padding at [6:8]
	iface.NumberOfPipes = binary.LittleEndian.Uint32(data[8:12])
	off := 12

	// The count is bounded before it is multiplied, so the product fits.
	if iface.NumberOfPipes > maxPipes || int64(iface.NumberOfPipes)*pipeInfoSize > int64(len(data)-off) {
		return nil, 0
	}
	if iface.NumberOfPipes > 0 {
		iface.Pipes = make([]*MSUSBPipe, iface.NumberOfPipes)
		for i := range iface.NumberOfPipes {
			p := &MSUSBPipe{}
			p.MaximumPacketSize = binary.LittleEndian.Uint16(data[off : off+2])
			// 2 bytes reserved at [off+2:off+4]
			p.MaximumTransferSize = binary.LittleEndian.Uint32(data[off+4 : off+8])
			p.PipeFlags = binary.LittleEndian.Uint32(data[off+8 : off+12])
			iface.Pipes[i] = p
			off += 12
		}
	}

	return iface, off
}

// writeMSUSBInterface writes iface as a
// TS_USBD_INTERFACE_INFORMATION_RESULT into buf and returns its size.
// NumberOfPipes counts the pipes written, which for a device that lists
// more endpoints than bNumEndpoints can differ from iface.NumberOfPipes.
func writeMSUSBInterface(buf []byte, iface *MSUSBInterface) int {
	off := 0
	// Length must reflect the RESULT format (16 + pipes×20), not the
	// REQUEST format (12 + pipes×12). The length must be recalculated
	// for the RESULT format before sending (MS-RDPEUSB 2.2.11).
	if len(iface.Pipes) > maxPipes {
		// Readers and backends keep at most maxPipes pipes.
		panic(fmt.Sprintf("urbdrc: interface with %d pipes", len(iface.Pipes)))
	}
	// At most maxPipes pipes, so the mask changes nothing; it only shows
	// that the count fits 16 bits.
	pipes := uint16(len(iface.Pipes) & maxPipes)
	binary.LittleEndian.PutUint16(buf[off:], interfaceResultSize+pipeResultSize*pipes)
	off += 2
	buf[off] = iface.InterfaceNumber
	off++
	buf[off] = iface.AlternateSetting
	off++
	buf[off] = iface.BInterfaceClass
	off++
	buf[off] = iface.BInterfaceSubClass
	off++
	buf[off] = iface.BInterfaceProtocol
	off++
	buf[off] = 0 // padding
	off++
	binary.LittleEndian.PutUint32(buf[off:], iface.InterfaceHandle)
	off += 4
	binary.LittleEndian.PutUint32(buf[off:], uint32(pipes))
	off += 4

	for _, p := range iface.Pipes {
		binary.LittleEndian.PutUint16(buf[off:], p.MaximumPacketSize)
		off += 2
		buf[off] = p.BEndpointAddress
		off++
		buf[off] = p.BInterval
		off++
		binary.LittleEndian.PutUint32(buf[off:], uint32(p.PipeType))
		off += 4
		binary.LittleEndian.PutUint32(buf[off:], p.PipeHandle)
		off += 4
		binary.LittleEndian.PutUint32(buf[off:], p.MaximumTransferSize)
		off += 4
		binary.LittleEndian.PutUint32(buf[off:], p.PipeFlags)
		off += 4
	}
	return off
}

// msusbInterfaceWriteSize returns the size of iface's result: 16 bytes and 20
// per pipe.
func msusbInterfaceWriteSize(iface *MSUSBInterface) int {
	return interfaceResultSize + len(iface.Pipes)*pipeResultSize
}

// WriteMSUSBInterfaceResult encodes iface for a TS_URB_SELECT_INTERFACE_RESULT,
// with all its pipes.
func WriteMSUSBInterfaceResult(iface *MSUSBInterface) []byte {
	size := msusbInterfaceWriteSize(iface)
	buf := make([]byte, size)
	writeMSUSBInterface(buf, iface)
	return buf
}
