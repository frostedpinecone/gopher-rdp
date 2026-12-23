// Package mcs implements the Multipoint Communication Service (T.125) protocol
// and the GCC (Generic Conference Control, T.124) structures used in RDP.
//
// This file contains GCC client and server data block types used within
// MCS Connect Initial/Response PDUs.
package mcs

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"unicode/utf16"

	"github.com/frostedpinecone/gopher-rdp/util"
)

// GCC data block types — client to server
const (
	ClientCoreDataType     uint16 = 0xC001
	ClientSecurityDataType uint16 = 0xC002
	ClientNetworkDataType  uint16 = 0xC003
	ClientClusterDataType  uint16 = 0xC004
	ClientMonitorDataType  uint16 = 0xC005
)

// GCC data block types — server to client
const (
	ServerCoreDataType     uint16 = 0x0C01
	ServerSecurityDataType uint16 = 0x0C02
	ServerNetworkDataType  uint16 = 0x0C03
)

// RDP version constants
const (
	VersionRDP4  uint32 = 0x00080001
	VersionRDP5  uint32 = 0x00080004
	VersionRDP10 uint32 = 0x00080005
	VersionRDP61 uint32 = 0x00080006
)

// Color depth constants (postBeta2ColorDepth in MS-RDPBCGR 2.2.1.3.2)
const (
	// ColorDepth4BPP is RNS_UD_COLOR_4BPP.
	ColorDepth4BPP uint16 = 0xCA00
	// ColorDepth8BPP is RNS_UD_COLOR_8BPP.
	ColorDepth8BPP uint16 = 0xCA01
	// ColorDepth15BPP is RNS_UD_COLOR_16BPP_555, 15 bits in 16.
	ColorDepth15BPP uint16 = 0xCA02
	// ColorDepth16BPP is RNS_UD_COLOR_16BPP_565.
	ColorDepth16BPP uint16 = 0xCA03
	// ColorDepth24BPP is RNS_UD_COLOR_24BPP.
	ColorDepth24BPP uint16 = 0xCA04
)

// High color depth constants
const (
	HighColor4BPP  uint16 = 0x0004
	HighColor8BPP  uint16 = 0x0008
	HighColor15BPP uint16 = 0x000F
	HighColor16BPP uint16 = 0x0010
	HighColor24BPP uint16 = 0x0018
)

// Supported color depth flags
const (
	SupportColor24BPP uint16 = 0x0001
	SupportColor16BPP uint16 = 0x0002
	SupportColor15BPP uint16 = 0x0004
	SupportColor32BPP uint16 = 0x0008
)

// Early capability flags
const (
	EarlyCapSupportErrInfoPDU       uint16 = 0x0001
	EarlyCapWant32BPPSession        uint16 = 0x0002
	EarlyCapSupportStatusInfoPDU    uint16 = 0x0004
	EarlyCapStrongAsymmetricKeys    uint16 = 0x0008
	EarlyCapValidConnectionType     uint16 = 0x0020
	EarlyCapSupportMonitorLayout    uint16 = 0x0040
	EarlyCapSupportDynvcGfxProtocol uint16 = 0x0100
)

// Keyboard types
const (
	KeyboardIBMPC     uint32 = 0x00000001
	KeyboardIBMAT     uint32 = 0x00000002
	KeyboardJapan     uint32 = 0x00000003
	KeyboardEnhanced  uint32 = 0x00000004
	KeyboardNokia1050 uint32 = 0x00000005
	KeyboardNokia9140 uint32 = 0x00000006
	KeyboardJapanese  uint32 = 0x00000007
)

// Connection type constants
const (
	ConnectionTypeModem      uint8 = 0x01
	ConnectionTypeBroadLow   uint8 = 0x02
	ConnectionTypeSatellite  uint8 = 0x03
	ConnectionTypeBroadHigh  uint8 = 0x04
	ConnectionTypeWAN        uint8 = 0x05
	ConnectionTypeLAN        uint8 = 0x06
	ConnectionTypeAutoDetect uint8 = 0x07
)

// SASSequenceRDP selects the RDP secure attention sequence.
const SASSequenceRDP uint16 = 0xAA03

// Channel option flags
const (
	ChannelOptionInitialized  uint32 = 0x80000000
	ChannelOptionEncryptRDP   uint32 = 0x40000000
	ChannelOptionEncryptSC    uint32 = 0x20000000
	ChannelOptionEncryptCS    uint32 = 0x10000000
	ChannelOptionPriHigh      uint32 = 0x08000000
	ChannelOptionPriMed       uint32 = 0x04000000
	ChannelOptionPriLow       uint32 = 0x02000000
	ChannelOptionCompressRDP  uint32 = 0x00800000
	ChannelOptionCompress     uint32 = 0x00400000
	ChannelOptionShowProtocol uint32 = 0x00200000
)

// ClientCoreData field sizes (bytes)
const (
	clientCoreFixedSize = 4 + 2 + 2 + 2 + 2 + 4 + 4 + // version..clientBuild
		32 + // clientName
		4 + 4 + 4 + // keyboard fields
		64 + // imeFileName
		2 + 2 + 4 + 2 + 2 + 2 + // postBeta2..earlyCapFlags
		64 + // clientDigProductId
		1 + 1 + 4 // connectionType, pad, serverSelectedProtocol
	// 212 bytes, plus 4 bytes for the block header.

	// clientCoreOptionalDPISize covers the five RDP 10 display fields.
	clientCoreOptionalDPISize = 4 + 4 + 2 + 4 + 4 // physW + physH + orientation + desktopScale + deviceScale = 18 bytes
)

// ClientCoreData represents the TS_UD_CS_CORE client data block.
type ClientCoreData struct {
	Version                uint32
	DesktopWidth           uint16
	DesktopHeight          uint16
	ColorDepth             uint16
	SASSequence            uint16
	KeyboardLayout         uint32
	ClientBuild            uint32
	ClientName             string // up to 15 UTF-16 code units plus a terminator
	KeyboardType           uint32
	KeyboardSubType        uint32
	KeyboardFunctionKey    uint32
	ImeFileName            string // 64 bytes UTF-16LE
	PostBeta2ColorDepth    uint16
	ClientProductID        uint16
	SerialNumber           uint32
	HighColorDepth         uint16
	SupportedColorDepths   uint16
	EarlyCapabilityFlags   uint16
	ClientDigProductID     string // 64 bytes UTF-16LE
	ConnectionType         uint8
	Pad1Octet              uint8
	ServerSelectedProtocol uint32

	// Optional DPI fields (RDP 10.0+, MS-RDPBCGR 2.2.1.3.2).
	// Set DesktopScaleFactor > 0 to include these in the encoded block.
	DesktopPhysicalWidth  uint32 // Physical width in mm
	DesktopPhysicalHeight uint32 // Physical height in mm
	DesktopOrientation    uint16 // 0, 90, 180, or 270
	DesktopScaleFactor    uint32 // 100–500 percent
	DeviceScaleFactor     uint32 // 100, 140, or 180
}

// Encode serializes ClientCoreData to bytes (without the block header).
func (c *ClientCoreData) Encode() []byte {
	size := clientCoreFixedSize
	if c.DesktopScaleFactor > 0 {
		size += clientCoreOptionalDPISize
	}
	buf := make([]byte, 0, size)
	le := binary.LittleEndian
	buf = le.AppendUint32(buf, c.Version)
	buf = le.AppendUint16(buf, c.DesktopWidth)
	buf = le.AppendUint16(buf, c.DesktopHeight)
	buf = le.AppendUint16(buf, c.ColorDepth)
	buf = le.AppendUint16(buf, c.SASSequence)
	buf = le.AppendUint32(buf, c.KeyboardLayout)
	buf = le.AppendUint32(buf, c.ClientBuild)
	buf = appendUTF16Field(buf, c.ClientName, 32)
	buf = le.AppendUint32(buf, c.KeyboardType)
	buf = le.AppendUint32(buf, c.KeyboardSubType)
	buf = le.AppendUint32(buf, c.KeyboardFunctionKey)
	buf = appendUTF16Field(buf, c.ImeFileName, 64)
	buf = le.AppendUint16(buf, c.PostBeta2ColorDepth)
	buf = le.AppendUint16(buf, c.ClientProductID)
	buf = le.AppendUint32(buf, c.SerialNumber)
	buf = le.AppendUint16(buf, c.HighColorDepth)
	buf = le.AppendUint16(buf, c.SupportedColorDepths)
	buf = le.AppendUint16(buf, c.EarlyCapabilityFlags)
	buf = appendUTF16Field(buf, c.ClientDigProductID, 64)
	buf = append(buf, c.ConnectionType, c.Pad1Octet)
	buf = le.AppendUint32(buf, c.ServerSelectedProtocol)

	if c.DesktopScaleFactor > 0 {
		buf = le.AppendUint32(buf, c.DesktopPhysicalWidth)
		buf = le.AppendUint32(buf, c.DesktopPhysicalHeight)
		buf = le.AppendUint16(buf, c.DesktopOrientation)
		buf = le.AppendUint32(buf, c.DesktopScaleFactor)
		buf = le.AppendUint32(buf, c.DeviceScaleFactor)
	}
	return buf
}

// EncodeBlock serializes ClientCoreData with type+length header.
func (c *ClientCoreData) EncodeBlock() []byte {
	data := c.Encode()
	return writeBlockHeader(ClientCoreDataType, data)
}

// ClientSecurityData represents the TS_UD_CS_SEC client security data block.
type ClientSecurityData struct {
	EncryptionMethods    uint32
	ExtEncryptionMethods uint32
}

// Encode serializes ClientSecurityData to bytes (without header).
func (c *ClientSecurityData) Encode() []byte {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint32(buf[0:4], c.EncryptionMethods)
	binary.LittleEndian.PutUint32(buf[4:8], c.ExtEncryptionMethods)
	return buf
}

// EncodeBlock serializes ClientSecurityData with type+length header.
func (c *ClientSecurityData) EncodeBlock() []byte {
	data := c.Encode()
	return writeBlockHeader(ClientSecurityDataType, data)
}

// Cluster redirection flags (MS-RDPBCGR 2.2.1.3.6)
const (
	RedirectionSupported          uint32 = 0x00000001
	RedirectedSessionIDFieldValid uint32 = 0x00000002
	RedirectionVersion5           uint32 = 0x04 // shifted left 2 in flags field
)

// ClientClusterData represents the TS_UD_CS_CLUSTER client data block.
type ClientClusterData struct {
	Flags               uint32
	RedirectedSessionID uint32
}

// Encode serializes ClientClusterData to bytes (without header).
func (c *ClientClusterData) Encode() []byte {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint32(buf[0:4], c.Flags)
	binary.LittleEndian.PutUint32(buf[4:8], c.RedirectedSessionID)
	return buf
}

// EncodeBlock serializes ClientClusterData with type+length header.
func (c *ClientClusterData) EncodeBlock() []byte {
	data := c.Encode()
	return writeBlockHeader(ClientClusterDataType, data)
}

// MonitorPrimary is the flag indicating the primary monitor in MonitorDef.
const MonitorPrimary uint32 = 0x00000001

// MonitorDef describes one monitor in virtual desktop coordinates.
type MonitorDef struct {
	Left, Top, Right, Bottom int32
	Flags                    uint32 // MonitorPrimary = 0x01
}

// ClientMonitorData represents a TS_UD_CS_MONITOR block.
type ClientMonitorData struct {
	Monitors []MonitorDef
}

// Encode returns the monitor payload, or nil if it cannot fit a block.
func (c *ClientMonitorData) Encode() []byte {
	block := c.EncodeBlock()
	if block == nil {
		return nil
	}
	return block[4:]
}

// EncodeBlock returns the monitor block, or nil on length overflow.
func (c *ClientMonitorData) EncodeBlock() []byte {
	// Header, zero flags, count, then 20 bytes per monitor.
	n := len(c.Monitors)
	if n > (math.MaxUint16-12)/20 {
		return nil
	}
	size := 12 + 20*uint16(n)
	buf := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(buf, ClientMonitorDataType)
	le.PutUint16(buf[2:], size)
	le.PutUint32(buf[8:], uint32(n))
	for i, m := range c.Monitors {
		dst := buf[12+20*i:]
		// Coordinates are signed, including monitors left of the primary.
		le.PutUint32(dst, uint32(int64(m.Left)&math.MaxUint32))
		le.PutUint32(dst[4:], uint32(int64(m.Top)&math.MaxUint32))
		le.PutUint32(dst[8:], uint32(int64(m.Right)&math.MaxUint32))
		le.PutUint32(dst[12:], uint32(int64(m.Bottom)&math.MaxUint32))
		le.PutUint32(dst[16:], m.Flags)
	}
	return buf
}

// ChannelDef represents a channel definition in the network data.
type ChannelDef struct {
	Name    string // 8 bytes, null-padded ASCII
	Options uint32
}

// ClientNetworkData represents the TS_UD_CS_NET client network data block.
type ClientNetworkData struct {
	Channels []ChannelDef
}

// Encode returns the channel payload, or nil if it cannot fit a block.
func (c *ClientNetworkData) Encode() []byte {
	block := c.EncodeBlock()
	if block == nil {
		return nil
	}
	return block[4:]
}

// EncodeBlock returns the network block, or nil on length overflow.
func (c *ClientNetworkData) EncodeBlock() []byte {
	// Header, count, then 12 bytes per channel.
	n := len(c.Channels)
	if n > (math.MaxUint16-8)/12 {
		return nil
	}
	size := 8 + 12*uint16(n)
	buf := make([]byte, size)
	binary.LittleEndian.PutUint16(buf, ClientNetworkDataType)
	binary.LittleEndian.PutUint16(buf[2:], size)
	binary.LittleEndian.PutUint32(buf[4:], uint32(n))
	for i, ch := range c.Channels {
		dst := buf[8+12*i:]
		copy(dst[:8], ch.Name)
		binary.LittleEndian.PutUint32(dst[8:], ch.Options)
	}
	return buf
}

// ServerCoreData represents the TS_UD_SC_CORE server core data block.
type ServerCoreData struct {
	Version              uint32
	ClientRequestedProto uint32
	EarlyCapabilityFlags uint32
}

// ServerSecurityData represents the TS_UD_SC_SEC server security data block.
type ServerSecurityData struct {
	EncryptionMethod uint32
	EncryptionLevel  uint32
	RawData          []byte // Rest of the data (random, certificate, etc.)
}

// ServerNetworkData represents the TS_UD_SC_NET server network data block.
type ServerNetworkData struct {
	IOChannelID uint16
	ChannelIDs  []uint16
}

// DecodeServerData parses the GCC conference response's server blocks.
// Returns server core, security, and network data blocks.
func DecodeServerData(log *slog.Logger, data []byte) (*ServerCoreData, *ServerSecurityData, *ServerNetworkData, error) {
	var core *ServerCoreData
	var sec *ServerSecurityData
	var net *ServerNetworkData

	offset := 0
	for offset+4 <= len(data) {
		blockType := binary.LittleEndian.Uint16(data[offset : offset+2])
		blockLen := int(binary.LittleEndian.Uint16(data[offset+2 : offset+4]))

		if blockLen < 4 || blockLen > len(data)-offset {
			return nil, nil, nil, fmt.Errorf("invalid GCC block length %d at offset %d", blockLen, offset)
		}

		blockData := data[offset+4 : offset+blockLen]

		switch blockType {
		case ServerCoreDataType:
			core = decodeServerCoreData(blockData)
		case ServerSecurityDataType:
			sec = decodeServerSecurityData(blockData)
		case ServerNetworkDataType:
			net = decodeServerNetworkData(blockData)
			if net == nil {
				return nil, nil, nil, fmt.Errorf("incomplete server network data")
			}
		}

		offset += blockLen
	}

	if core != nil {
		log.LogAttrs(context.Background(), slog.LevelDebug, "GCC server core", util.Hex8("version", core.Version),
			util.Hex8("clientRequestedProtocols", core.ClientRequestedProto), util.Hex8("earlyCapFlags", core.EarlyCapabilityFlags))
	}
	if sec != nil {
		log.LogAttrs(context.Background(), slog.LevelDebug, "GCC server security", util.Hex8("encMethod", sec.EncryptionMethod), util.Hex8("encLevel", sec.EncryptionLevel))
	}
	if net != nil {
		log.LogAttrs(context.Background(), slog.LevelDebug, "GCC server network", slog.Int("ioChannel", int(net.IOChannelID)), slog.Int("channels", len(net.ChannelIDs)))
	}
	if net == nil {
		return core, sec, nil, fmt.Errorf("server network data not found in response")
	}

	return core, sec, net, nil
}

// decodeServerCoreData reads the version and optional capability fields.
func decodeServerCoreData(data []byte) *ServerCoreData {
	sc := &ServerCoreData{}
	if len(data) >= 4 {
		sc.Version = binary.LittleEndian.Uint32(data[0:4])
	}
	if len(data) >= 8 {
		sc.ClientRequestedProto = binary.LittleEndian.Uint32(data[4:8])
	}
	if len(data) >= 12 {
		sc.EarlyCapabilityFlags = binary.LittleEndian.Uint32(data[8:12])
	}
	return sc
}

// decodeServerSecurityData copies any trailing certificate and random data.
func decodeServerSecurityData(data []byte) *ServerSecurityData {
	ss := &ServerSecurityData{}
	if len(data) >= 4 {
		ss.EncryptionMethod = binary.LittleEndian.Uint32(data[0:4])
	}
	if len(data) >= 8 {
		ss.EncryptionLevel = binary.LittleEndian.Uint32(data[4:8])
	}
	if len(data) > 8 {
		ss.RawData = make([]byte, len(data)-8)
		copy(ss.RawData, data[8:])
	}
	return ss
}

// decodeServerNetworkData checks that all advertised channel IDs fit.
func decodeServerNetworkData(data []byte) *ServerNetworkData {
	if len(data) < 4 {
		return nil
	}
	count := int(binary.LittleEndian.Uint16(data[2:4]))
	if count > (len(data)-4)/2 {
		return nil
	}
	sn := &ServerNetworkData{IOChannelID: binary.LittleEndian.Uint16(data)}
	if count > 0 {
		sn.ChannelIDs = make([]uint16, count)
	}
	for i := range sn.ChannelIDs {
		sn.ChannelIDs[i] = binary.LittleEndian.Uint16(data[4+2*i:])
	}
	return sn
}

// writeBlockHeader adds the type and length to a fixed-size GCC payload.
func writeBlockHeader(blockType uint16, data []byte) []byte {
	size := len(data)
	if size > math.MaxUint16-4 {
		return nil
	}
	buf := make([]byte, 4+size)
	binary.LittleEndian.PutUint16(buf, blockType)
	binary.LittleEndian.PutUint16(buf[2:], 4+uint16(size))
	copy(buf[4:], data)
	return buf
}

// appendUTF16Field appends a zero-padded UTF-16LE field of size bytes.
// Reserve a terminator and only write complete surrogate pairs.
func appendUTF16Field(dst []byte, s string, size int) []byte {
	end := len(dst) + size
	var units [2]uint16
	for _, r := range s {
		encoded := utf16.AppendRune(units[:0], r)
		if end-len(dst) < 2*len(encoded)+2 {
			break
		}
		for _, word := range encoded {
			dst = binary.LittleEndian.AppendUint16(dst, word)
		}
	}
	return append(dst, make([]byte, end-len(dst))...)
}

// DefaultClientName is the name the client gives itself in its core
// data and licensing requests.
const DefaultClientName = "gopher-rdp"

// DefaultClientCoreData returns a ClientCoreData with sensible RDP defaults.
func DefaultClientCoreData(width, height, depth uint16, selectedProtocol uint32) *ClientCoreData {
	highColor, postBeta2, supportedDepths := mapColorDepth(depth)

	earlyFlags := EarlyCapSupportErrInfoPDU | EarlyCapStrongAsymmetricKeys |
		EarlyCapValidConnectionType
	if depth == 32 {
		earlyFlags |= EarlyCapWant32BPPSession
	}

	return &ClientCoreData{
		Version:                VersionRDP5,
		DesktopWidth:           width,
		DesktopHeight:          height,
		ColorDepth:             ColorDepth8BPP,
		SASSequence:            SASSequenceRDP,
		KeyboardLayout:         0x00000409, // US English
		ClientBuild:            2600,
		ClientName:             DefaultClientName,
		KeyboardType:           KeyboardEnhanced,
		KeyboardSubType:        0,
		KeyboardFunctionKey:    12,
		PostBeta2ColorDepth:    postBeta2,
		ClientProductID:        1,
		SerialNumber:           0,
		HighColorDepth:         highColor,
		SupportedColorDepths:   supportedDepths,
		EarlyCapabilityFlags:   earlyFlags,
		ConnectionType:         ConnectionTypeLAN,
		ServerSelectedProtocol: selectedProtocol,
	}
}

// mapColorDepth converts a color depth (bits per pixel) to the various
// depth fields needed in ClientCoreData.
func mapColorDepth(depth uint16) (highColor, postBeta2 uint16, supported uint16) {
	supported = SupportColor24BPP | SupportColor16BPP | SupportColor15BPP | SupportColor32BPP
	switch depth {
	case 8:
		highColor = HighColor8BPP
		postBeta2 = ColorDepth8BPP
	case 15:
		highColor = HighColor15BPP
		postBeta2 = ColorDepth15BPP
	case 16:
		highColor = HighColor16BPP
		postBeta2 = ColorDepth16BPP
	case 32:
		highColor = HighColor24BPP // 32bpp uses 24 in HighColorDepth + earlyCapFlag
		postBeta2 = ColorDepth24BPP
	default: // 24
		highColor = HighColor24BPP
		postBeta2 = ColorDepth24BPP
	}
	return
}
