// Package rdpdr implements the MS-RDPEFS (Remote Desktop Protocol: File
// System Virtual Channel Extension) for redirecting local disk drives to
// an RDP server.
//
// The handler manages the RDPDR static virtual channel initialization
// sequence and dispatches I/O requests to registered disk devices.
package rdpdr

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf16"
)

// Shared header Component values (MS-RDPEFS 2.2.1.1)
const (
	ComponentRDPDR uint16 = 0x4472 // "Dr" — device redirection
	ComponentPRTYP uint16 = 0x5052 // "PR" — printing
)

// Shared header PacketID values (MS-RDPEFS 2.2.1.1)
const (
	PakIDServerAnnounce     uint16 = 0x496E // Server Announce Request
	PakIDClientIDConfirm    uint16 = 0x4343 // Client Announce Reply / Server Client ID Confirm (same ID)
	PakIDClientNameReq      uint16 = 0x434E // Client Name Request
	PakIDServerCoreCap      uint16 = 0x5350 // Server Core Capability Request
	PakIDClientCoreCap      uint16 = 0x4350 // Client Core Capability Response
	PakIDDeviceListAnnounce uint16 = 0x4441 // Client Device List Announce
	PakIDDeviceReply        uint16 = 0x6472 // Server Device Announce Response
	PakIDDeviceIORequest    uint16 = 0x4952 // Server Device I/O Request
	PakIDDeviceIOCompletion uint16 = 0x4943 // Client Device I/O Completion
	PakIDDeviceListRemove   uint16 = 0x444D // Client Device List Remove
	PakIDUserLoggedOn       uint16 = 0x554C // Server User Logged On

	// PakIDPrnCacheData is the Server Printer Cache Data packet of the
	// printer component (MS-RDPEPC 2.2.2.3).
	PakIDPrnCacheData uint16 = 0x5043
)

// Device types (MS-RDPEFS 2.2.1.3)
const (
	DeviceTypeSerial    uint32 = 0x00000001
	DeviceTypeParallel  uint32 = 0x00000002
	DeviceTypePrinter   uint32 = 0x00000004
	DeviceTypeDisk      uint32 = 0x00000008
	DeviceTypeSmartcard uint32 = 0x00000020
)

// invalidPortHandle is the sentinel value for a closed port handle. On Unix
// this equals -1 (as uintptr); on Windows it equals INVALID_HANDLE_VALUE.
const invalidPortHandle = ^uintptr(0)

// Device is the interface that all redirected devices must implement.
// HandleIRP runs on the goroutine that calls [Handler.ProcessPDU], whose
// caller reuses the request's payload once HandleIRP returns. A drive's
// HandleIRP runs on its queue's goroutine, with a copy of the payload.
type Device interface {
	ID() uint32
	Type() uint32
	Name() string
	HandleIRP(h *Handler, req *IORequest)
}

// Capability types (MS-RDPEFS 2.2.2.1)
const (
	CapGeneralType uint16 = 0x0001
	CapPrinterType uint16 = 0x0002
	CapPortType    uint16 = 0x0003
	CapDriveType   uint16 = 0x0004
	CapSmartCard   uint16 = 0x0005
)

// General capability version (MS-RDPEFS 2.2.2.7.1)
const (
	GeneralCapVersion1 uint32 = 0x00000001
	GeneralCapVersion2 uint32 = 0x00000002
)

// I/O code 1 flags (MS-RDPEFS 2.2.2.7.1)
const (
	IOCode1FirstRDPDR  uint32 = 0x00000001
	IOCode1ReadWrite   uint32 = 0x00000002
	IOCode1DeviceCtl   uint32 = 0x00000004
	IOCode1QueryVolume uint32 = 0x00000008
	IOCode1QueryInfo   uint32 = 0x00000010
	IOCode1SetInfo     uint32 = 0x00000020
	IOCode1QueryDir    uint32 = 0x00000040
	IOCode1NotifyDir   uint32 = 0x00000080
	IOCode1LockCtl     uint32 = 0x00000100
)

// Extra flags 1 (MS-RDPEFS 2.2.2.7.1)
const (
	ExtraFlags1AllowUsers uint32 = 0x00000001
)

// IRP major function codes (MS-RDPEFS 2.2.1.4)
const (
	IrpCreate        uint32 = 0x00000000 // IRP_MJ_CREATE
	IrpClose         uint32 = 0x00000002 // IRP_MJ_CLOSE
	IrpRead          uint32 = 0x00000003 // IRP_MJ_READ
	IrpWrite         uint32 = 0x00000004 // IRP_MJ_WRITE
	IrpQueryInfo     uint32 = 0x00000005 // IRP_MJ_QUERY_INFORMATION
	IrpSetInfo       uint32 = 0x00000006 // IRP_MJ_SET_INFORMATION
	IrpQueryVolume   uint32 = 0x0000000A // IRP_MJ_QUERY_VOLUME_INFORMATION
	IrpSetVolume     uint32 = 0x0000000B // IRP_MJ_SET_VOLUME_INFORMATION
	IrpDirControl    uint32 = 0x0000000C // IRP_MJ_DIRECTORY_CONTROL
	IrpDeviceControl uint32 = 0x0000000E // IRP_MJ_DEVICE_CONTROL
	IrpLockControl   uint32 = 0x00000011 // IRP_MJ_LOCK_CONTROL
)

// IRP minor function codes
const (
	IrpMnQueryDir  uint32 = 0x00000001
	IrpMnNotifyDir uint32 = 0x00000002
)

// NTSTATUS codes (subset used by MS-RDPEFS)
const (
	StatusSuccess              uint32 = 0x00000000
	StatusTimeout              uint32 = 0x00000102
	StatusNoMoreFiles          uint32 = 0x80000006
	StatusAccessDenied         uint32 = 0xC0000022
	StatusObjectNameInvalid    uint32 = 0xC0000033
	StatusObjectNameNotFound   uint32 = 0xC0000034
	StatusObjectNameCollision  uint32 = 0xC0000035
	StatusNoSuchFile           uint32 = 0xC000000F
	StatusInvalidHandle        uint32 = 0xC0000008
	StatusSharingViolation     uint32 = 0xC0000043
	StatusLockNotGranted       uint32 = 0xC0000055
	StatusRangeNotLocked       uint32 = 0xC000007E
	StatusInvalidLockRange     uint32 = 0xC00001A1
	StatusNotADirectory        uint32 = 0xC0000103
	StatusFileIsADirectory     uint32 = 0xC00000BA
	StatusNotSupported         uint32 = 0xC00000BB
	StatusDirectoryNotEmpty    uint32 = 0xC0000101
	StatusInvalidParameter     uint32 = 0xC000000D
	StatusInvalidDeviceRequest uint32 = 0xC0000010
	StatusNotAReparsePoint     uint32 = 0xC0000275
	StatusObjectPathNotFound   uint32 = 0xC000003A
	StatusDiskFull             uint32 = 0xC000007F
	StatusEndOfFile            uint32 = 0xC0000011
	StatusUnsuccessful         uint32 = 0xC0000001
	StatusTooManyOpenedFiles   uint32 = 0xC000011F
)

// NTSTATUS codes for requests that wait in the client.
const (
	// StatusCancelled answers a port's reads and writes that an abort
	// ended, pending reads and queued writes on close, and a lock request
	// whose file closed while it waited.
	StatusCancelled uint32 = 0xC0000120
	// StatusInsufficientResources answers a read or write past a port's
	// limits and a lock request past a drive's limits.
	StatusInsufficientResources uint32 = 0xC000009A
)

// Create disposition values (MS-SMB2 2.2.13)
const (
	FileSupersede   uint32 = 0x00000000
	FileOpen        uint32 = 0x00000001
	FileCreate      uint32 = 0x00000002
	FileOpenIf      uint32 = 0x00000003
	FileOverwrite   uint32 = 0x00000004
	FileOverwriteIf uint32 = 0x00000005
)

// Create options (MS-SMB2 2.2.13)
const (
	FileDirectoryFile    uint32 = 0x00000001
	FileNonDirectoryFile uint32 = 0x00000040
	FileDeleteOnClose    uint32 = 0x00001000
)

// File information classes (MS-FSCC)
const (
	FileDirectoryInformation     uint32 = 1
	FileFullDirectoryInformation uint32 = 2
	FileBothDirectoryInformation uint32 = 3
	FileBasicInformation         uint32 = 4
	FileStandardInformation      uint32 = 5
	FileRenameInformation        uint32 = 10
	FileNamesInformation         uint32 = 12
	FileDispositionInformation   uint32 = 13
	FileAllocationInformation    uint32 = 19
	FileEndOfFileInformation     uint32 = 20
	FileAttributeTagInformation  uint32 = 35
)

// Volume information classes (MS-FSCC)
const (
	FileFsVolumeInformation    uint32 = 1
	FileFsSizeInformation      uint32 = 3
	FileFsAttributeInformation uint32 = 5
	FileFsFullSizeInformation  uint32 = 7
	FileFsDeviceInformation    uint32 = 4
)

// File attributes (MS-FSCC 2.6)
const (
	FileAttrReadOnly  uint32 = 0x00000001
	FileAttrHidden    uint32 = 0x00000002
	FileAttrDirectory uint32 = 0x00000010
	FileAttrNormal    uint32 = 0x00000080
	FileAttrArchive   uint32 = 0x00000020
)

// Create information values returned in IO completion
const (
	FileSuperseded  uint8 = 0x00
	FileOpened      uint8 = 0x01
	FileCreated     uint8 = 0x02
	FileOverwritten uint8 = 0x03
)

// IORequest holds the parsed fields of a DR_DEVICE_IOREQUEST.
type IORequest struct {
	DeviceID     uint32
	FileID       uint32
	CompletionID uint32
	MajorFn      uint32
	MinorFn      uint32
	Payload      []byte // remaining bytes after the 20-byte header
}

// Handler manages the RDPDR static virtual channel.
type Handler struct {
	sendFn          func([]byte) error
	log             *slog.Logger
	clientID        uint32
	versionMajor    uint16
	versionMinor    uint16
	computerName    string
	userLoggedOn    bool   // true after Server User Logged On received
	gotServerCap    bool   // true after Server Core Capability Request received
	gotIDConfirm    bool   // true after Server Client ID Confirm received
	serverCapGenVer uint32 // server's general capability version (1 or 2)
	serverIOCode1   uint32 // server's ioCode1 from general capability
	mu              sync.Mutex
	devices         map[uint32]Device
	queues          map[uint32]*requestQueue // of the drives, by device ID
	portIDs         atomic.Uint64            // file IDs for all port opens in this session
	largestReply    atomic.Int64             // the most output bytes of one completion
}

// NewHandler creates an RDPDR handler.
// sendFn writes data to the "rdpdr" static virtual channel.
func NewHandler(sendFn func([]byte) error, log *slog.Logger, computerName string) *Handler {
	return &Handler{
		sendFn:       sendFn,
		log:          log,
		computerName: computerName,
		devices:      make(map[uint32]Device),
		queues:       make(map[uint32]*requestQueue),
	}
}

// AddDrive registers a disk device for redirection. Its requests run in
// order on a goroutine of their own. [Handler.ProcessPDU] waits for
// space when the drive's queue fills.
func (h *Handler) AddDrive(deviceID uint32, name, localPath string, readOnly bool) {
	h.AddDriveUntil(deviceID, name, localPath, readOnly, nil)
}

// AddDriveUntil registers a drive as [Handler.AddDrive] does. Closing
// done stops admission, wakes a waiting [Handler.ProcessPDU] and
// prevents queued requests from starting. Call [Handler.Close] to
// release the drive once any operation already running returns.
func (h *Handler) AddDriveUntil(deviceID uint32, name, localPath string, readOnly bool, done <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	dev := NewDiskDevice(deviceID, name, localPath, readOnly, h.log)
	h.devices[deviceID] = dev
	h.queues[deviceID] = &requestQueue{dev: dev, done: done}
}

// AddSerial registers a serial port device for redirection.
func (h *Handler) AddSerial(deviceID uint32, name, path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.devices[deviceID] = NewSerialDevice(deviceID, name, path, h.log)
}

// AddParallel registers a parallel port device for redirection.
func (h *Handler) AddParallel(deviceID uint32, name, path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.devices[deviceID] = NewParallelDevice(deviceID, name, path, h.log)
}

// AddPrinter registers a printer device for redirection.
func (h *Handler) AddPrinter(deviceID uint32, name, driverName, outputDir, ippURL string, isDefault bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.devices[deviceID] = NewPrinterDevice(deviceID, name, driverName, outputDir, ippURL, isDefault, h.log)
}

// AddSmartcard registers a smart card device for redirection. The
// device takes backend over and closes it when the handler closes.
func (h *Handler) AddSmartcard(deviceID uint32, backend ScardBackend) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.devices[deviceID] = NewSmartcardDevice(deviceID, backend, h.log)
}

// Close releases resources held by RDPDR devices: it cancels waiting
// smart card calls and closes the smart card backend, and closes the
// files of drives and the handles of serial and parallel ports. Printers
// drop unfinished jobs and stop submitting others. A drive drops the
// requests that wait for it. One that is in the middle of a request
// closes its files when that request returns, which Close does not wait
// for. Close logs how many requests waited for each drive at most.
func (h *Handler) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, dev := range h.devices {
		q := h.queues[id]
		if q == nil {
			closeDevice(dev)
			continue
		}
		// What the limits on a drive's waiting requests are judged by.
		if use := q.close(); use.requests > 0 {
			h.log.LogAttrs(context.Background(), slog.LevelInfo, "drive requests",
				slog.String("device", dev.Name()), slog.Int("requests", use.requests),
				slog.Int("mostWaiting", use.peakWaiting), slog.Int("mostWaitingBytes", use.peakBytes),
				slog.Int("largestRequest", use.largest), slog.Int("stalls", use.stalls),
				slog.Int64("largestReply", h.largestReply.Load()))
		}
	}
}

// ProcessPDU dispatches an incoming RDPDR PDU based on the shared header.
func (h *Handler) ProcessPDU(data []byte) {
	if len(data) < 4 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "PDU too short", slog.Int("len", len(data)))
		return
	}

	component := binary.LittleEndian.Uint16(data[0:2])
	packetID := binary.LittleEndian.Uint16(data[2:4])
	body := data[4:]

	switch component {
	case ComponentRDPDR:
		switch packetID {
		case PakIDServerAnnounce:
			h.handleServerAnnounce(body)
		case PakIDServerCoreCap:
			h.handleServerCoreCap(body)
		case PakIDClientIDConfirm:
			h.handleClientIDConfirm(body)
		case PakIDDeviceReply:
			h.handleDeviceReply(body)
		case PakIDDeviceIORequest:
			h.handleIORequest(body)
		case PakIDUserLoggedOn:
			h.handleUserLoggedOn()
		default:
			h.log.LogAttrs(context.Background(), slog.LevelWarn, "unhandled packet ID",
				slog.Int("packetID", int(packetID)))
		}
	case ComponentPRTYP:
		h.handlePrinterComponent(packetID, body)
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unexpected component",
			slog.Int("component", int(component)))
	}
}

// handleServerAnnounce processes Server Announce Request and sends Client
// Announce Reply and Client Name Request.
func (h *Handler) handleServerAnnounce(body []byte) {
	if len(body) < 8 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "Server Announce too short")
		return
	}

	h.versionMajor = binary.LittleEndian.Uint16(body[0:2])
	h.versionMinor = binary.LittleEndian.Uint16(body[2:4])
	h.clientID = binary.LittleEndian.Uint32(body[4:8])

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "Server Announce",
		slog.Int("versionMajor", int(h.versionMajor)),
		slog.Int("versionMinor", int(h.versionMinor)),
		slog.Int("clientID", int(h.clientID)))

	// Send Client Announce Reply (version 1.13)
	reply := make([]byte, 12)
	binary.LittleEndian.PutUint16(reply[0:2], ComponentRDPDR)
	binary.LittleEndian.PutUint16(reply[2:4], PakIDClientIDConfirm)
	binary.LittleEndian.PutUint16(reply[4:6], 1)      // versionMajor
	binary.LittleEndian.PutUint16(reply[6:8], 0x000C) // versionMinor = RDP6X (max supported)
	binary.LittleEndian.PutUint32(reply[8:12], h.clientID)

	if err := h.sendFn(reply); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "send announce reply failed",
			slog.Any("err", err))
		return
	}

	// Send Client Name Request (Unicode)
	h.sendClientName()
}

// sendClientName sends the DR_CORE_CLIENT_NAME_REQ PDU.
func (h *Handler) sendClientName() {
	nameUTF16 := encodeUTF16LE(h.computerName)
	// Add null terminator
	nameUTF16 = append(nameUTF16, 0, 0)

	// SharedHeader(4) + UnicodeFlag(4) + CodePage(4) + ComputerNameLen(4) + ComputerName(variable)
	pdu := make([]byte, 16+len(nameUTF16))
	binary.LittleEndian.PutUint16(pdu[0:2], ComponentRDPDR)
	binary.LittleEndian.PutUint16(pdu[2:4], PakIDClientNameReq)
	binary.LittleEndian.PutUint32(pdu[4:8], 1) // unicodeFlag = 1
	// codePage = 0 (offset 8, already zero)
	binary.LittleEndian.PutUint32(pdu[12:16], length32(nameUTF16))
	copy(pdu[16:], nameUTF16)

	if err := h.sendFn(pdu); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "send client name failed",
			slog.Any("err", err))
	}
}

// handleServerCoreCap processes Server Core Capability Request. The
// client answers once both it and Server Client ID Confirm have arrived.
func (h *Handler) handleServerCoreCap(body []byte) {
	if len(body) < 4 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "Server Core Caps too short")
		return
	}

	numCaps := binary.LittleEndian.Uint16(body[0:2])
	// padding at body[2:4]

	// Parse individual capability sets to extract versions
	off := 4
	for i := 0; i < int(numCaps) && off+4 <= len(body); i++ {
		capType := binary.LittleEndian.Uint16(body[off : off+2])
		capLen := binary.LittleEndian.Uint16(body[off+2 : off+4])
		if capLen < 4 || off+int(capLen) > len(body) {
			break
		}
		var capVer uint32
		if capLen >= 8 {
			capVer = binary.LittleEndian.Uint32(body[off+4 : off+8])
		}
		if capType == CapGeneralType {
			h.serverCapGenVer = capVer
			// ioCode1 is at offset 20 within the general capability set
			if capLen >= 24 {
				h.serverIOCode1 = binary.LittleEndian.Uint32(body[off+20 : off+24])
			}
		}
		h.log.LogAttrs(context.Background(), slog.LevelDebug, "server cap",
			slog.Int("type", int(capType)),
			slog.Int("len", int(capLen)),
			slog.Int("version", int(capVer)))
		off += int(capLen)
	}

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "Server Core Caps",
		slog.Int("numCaps", int(numCaps)),
		slog.Int("generalVersion", int(h.serverCapGenVer)))

	h.gotServerCap = true
	h.trySendCapAndDeviceList()
}

// sendCoreCapResponse sends DR_CORE_CAPABILITY_RSP (MS-RDPEFS 2.2.2.8):
// the General and Drive capability sets, and the Port, Printer and Smart
// Card sets when such a device is redirected.
func (h *Handler) sendCoreCapResponse() {
	var hasPort, hasPrinter bool
	var smartcards uint32
	for _, dev := range h.devices {
		switch dev.Type() {
		case DeviceTypeSerial, DeviceTypeParallel:
			hasPort = true
		case DeviceTypePrinter:
			hasPrinter = true
		case DeviceTypeSmartcard:
			smartcards++
		}
	}
	sets := [][]byte{h.generalCapability(smartcards), capabilitySet(CapDriveType, GeneralCapVersion2)}
	numCaps := uint16(2)
	for _, opt := range []struct {
		present bool
		capType uint16
	}{{hasPort, CapPortType}, {hasPrinter, CapPrinterType}, {smartcards > 0, CapSmartCard}} {
		if opt.present {
			sets = append(sets, capabilitySet(opt.capType, GeneralCapVersion1))
			numCaps++
		}
	}
	// numCapabilities(2) and 2 bytes of padding, then the sets.
	pdu := binary.LittleEndian.AppendUint16(EncodeSharedHeader(ComponentRDPDR, PakIDClientCoreCap), numCaps)
	pdu = append(append(pdu, 0, 0), slices.Concat(sets...)...)
	if err := h.sendFn(pdu); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "send core cap response failed",
			slog.Any("err", err))
	}
}

// capabilitySet returns a capability set with only its
// CAPABILITY_HEADER: type, length 8 and version.
func capabilitySet(capType uint16, version uint32) []byte {
	b := binary.LittleEndian.AppendUint16(nil, capType)
	return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint16(b, 8), version)
}

// generalCapability returns the client's GENERAL_CAPS_SET (MS-RDPEFS
// 2.2.2.7.1), 44 bytes, for the given number of smart card devices.
// ioCode1 is the server's, or every I/O code when the server sent none.
func (h *Handler) generalCapability(smartcards uint32) []byte {
	ioCode1 := h.serverIOCode1 & 0x0000FFFF
	if ioCode1 == 0 {
		ioCode1 = 0x0000FFFF
	}
	le := binary.LittleEndian
	b := le.AppendUint32(le.AppendUint16(le.AppendUint16(nil, CapGeneralType), 44), GeneralCapVersion2)
	b = le.AppendUint32(le.AppendUint32(b, 0), 0)          // osType, osVersion
	b = le.AppendUint16(le.AppendUint16(b, 1), 0x000C)     // protocolMajorVersion, protocolMinorVersion (RDP6X)
	b = le.AppendUint32(le.AppendUint32(b, ioCode1), 0)    // ioCode1, ioCode2
	b = le.AppendUint32(b, 0x00000007)                     // extendedPDU: DEVICE_REMOVE, DISPLAY_NAME, USER_LOGGEDON
	b = le.AppendUint32(le.AppendUint32(b, 0x00000001), 0) // extraFlags1: ENABLE_ASYNCIO; extraFlags2
	return le.AppendUint32(b, smartcards)                  // SpecialTypeDeviceCap
}

// handleClientIDConfirm processes Server Client ID Confirm. The client
// answers once both it and Server Core Capability Request have arrived.
func (h *Handler) handleClientIDConfirm(body []byte) {
	if len(body) < 8 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "Client ID Confirm too short")
		return
	}

	h.versionMajor = binary.LittleEndian.Uint16(body[0:2])
	h.versionMinor = binary.LittleEndian.Uint16(body[2:4])
	h.clientID = binary.LittleEndian.Uint32(body[4:8])

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "Client ID Confirm",
		slog.Int("clientID", int(h.clientID)))

	h.gotIDConfirm = true
	h.trySendCapAndDeviceList()
}

// trySendCapAndDeviceList sends the capability response and device list
// once both Server Core Capability Request and Server Client ID Confirm
// have arrived. Disk drives are NOT announced until User Logged On
// (MS-RDPEFS 3.2.5.1.4).
func (h *Handler) trySendCapAndDeviceList() {
	if !h.gotServerCap || !h.gotIDConfirm {
		return
	}
	h.sendCoreCapResponse()
	// Send empty device list pre-logon. All devices (disk, serial, parallel)
	// are announced after Server User Logged On (MS-RDPEFS 3.2.5.1.4).
	h.sendDeviceListFiltered(false)
}

// handleUserLoggedOn processes Server User Logged On by announcing every device
// but the smart cards.
func (h *Handler) handleUserLoggedOn() {
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "user logged on, announcing drives")
	h.userLoggedOn = true
	h.sendDeviceListFiltered(true)
}

// sendDeviceListFiltered sends DR_CORE_DEVICELIST_ANNOUNCE_REQ
// (MS-RDPEFS 2.2.2.9) with the devices in device ID order: before the
// user logs on (includeDevices false) only the smart cards, afterwards
// every other device (MS-RDPEFS 3.2.5.1.4).
func (h *Handler) sendDeviceListFiltered(includeDevices bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	ports := h.printerPortsLocked()
	var count uint32
	var entries []byte
	for _, dev := range h.sortedDevicesLocked() {
		if (dev.Type() == DeviceTypeSmartcard) == includeDevices {
			continue
		}
		entries = append(entries, deviceAnnounce(dev, ports[dev.ID()])...)
		count++
	}
	pdu := binary.LittleEndian.AppendUint32(EncodeSharedHeader(ComponentRDPDR, PakIDDeviceListAnnounce), count)
	pdu = append(pdu, entries...)
	if count > 0 {
		h.log.LogAttrs(context.Background(), slog.LevelDebug, "device list PDU",
			slog.String("hex", fmt.Sprintf("%x", pdu)))
	}
	if err := h.sendFn(pdu); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "send device list failed",
			slog.Any("err", err))
	}
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "device list announced",
		slog.Int("devices", int(count)))
}

// sortedDevicesLocked returns the devices in device ID order. Caller must
// hold h.mu.
func (h *Handler) sortedDevicesLocked() []Device {
	devs := slices.Collect(maps.Values(h.devices))
	slices.SortFunc(devs, func(a, b Device) int { return cmp.Compare(a.ID(), b.ID()) })
	return devs
}

// printerPortsLocked returns each printer's PreferredDosName, "PRNn",
// numbered in device ID order (MS-RDPEPC 2.2.2.1), by device ID. Caller
// must hold h.mu.
func (h *Handler) printerPortsLocked() map[uint32]string {
	ports := make(map[uint32]string)
	for _, dev := range h.sortedDevicesLocked() {
		if dev.Type() == DeviceTypePrinter {
			ports[dev.ID()] = fmt.Sprintf("PRN%d", len(ports))
		}
	}
	return ports
}

// deviceAnnounce returns a DEVICE_ANNOUNCE (MS-RDPEFS 2.2.1.3):
// DeviceType, DeviceId, PreferredDosName, DeviceDataLength and
// DeviceData. A printer is announced on port, its "PRNn" port name.
func deviceAnnounce(dev Device, port string) []byte {
	var dosName [8]byte
	var data []byte
	switch dev.Type() {
	case DeviceTypePrinter:
		copy(dosName[:], port)
		if pd, ok := dev.(*PrinterDevice); ok {
			data = pd.DeviceData()
		}
	case DeviceTypeSmartcard:
		// No DeviceData; PreferredDosName from the name.
		copyDosName(&dosName, dev.Name())
	default:
		copyDosName(&dosName, dev.Name())
		// DeviceData of a drive or port: the full name as null-terminated
		// ASCII (MS-RDPEFS 2.2.1.3, MS-RDPESP 2.2.2.1), as the Microsoft
		// client sends it. Windows reads it as ASCII, so a UTF-16 name
		// shows only its first character.
		data = append([]byte(dev.Name()), 0)
	}
	le := binary.LittleEndian
	b := le.AppendUint32(le.AppendUint32(nil, dev.Type()), dev.ID())
	b = le.AppendUint32(append(b, dosName[:]...), length32(data))
	return append(b, data...)
}

// copyDosName copies the first seven bytes of name into a
// PreferredDosName, replacing each non-ASCII byte with '_'; the eighth
// byte stays the null terminator.
func copyDosName(dosName *[8]byte, name string) {
	for i := 0; i < 7 && i < len(name); i++ {
		c := name[i]
		if c > 0x7F {
			c = '_'
		}
		dosName[i] = c
	}
}

// handleDeviceReply processes Server Device Announce Response.
func (h *Handler) handleDeviceReply(body []byte) {
	if len(body) < 8 {
		return
	}
	deviceID := binary.LittleEndian.Uint32(body[0:4])
	resultCode := binary.LittleEndian.Uint32(body[4:8])

	if resultCode == StatusSuccess {
		h.log.LogAttrs(context.Background(), slog.LevelInfo, "device accepted",
			slog.Int("deviceID", int(deviceID)))
	} else {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "device rejected",
			slog.Int("deviceID", int(deviceID)),
			slog.String("status", fmt.Sprintf("0x%08X", resultCode)))
	}
}

// handleIORequest parses DR_DEVICE_IOREQUEST and dispatches to the
// appropriate device: a drive's request to its queue, and any other
// device's on this goroutine.
func (h *Handler) handleIORequest(body []byte) {
	if len(body) < 20 {
		h.log.LogAttrs(context.Background(), slog.LevelError, "IO request too short")
		return
	}

	req := &IORequest{
		DeviceID:     binary.LittleEndian.Uint32(body[0:4]),
		FileID:       binary.LittleEndian.Uint32(body[4:8]),
		CompletionID: binary.LittleEndian.Uint32(body[8:12]),
		MajorFn:      binary.LittleEndian.Uint32(body[12:16]),
		MinorFn:      binary.LittleEndian.Uint32(body[16:20]),
		Payload:      body[20:],
	}

	h.log.LogAttrs(context.Background(), slog.LevelDebug, "IO request",
		slog.Int("deviceID", int(req.DeviceID)),
		slog.Int("fileID", int(req.FileID)),
		slog.Int("completionID", int(req.CompletionID)),
		slog.String("majorFn", irpMajorName(req.MajorFn)),
		slog.Int("minorFn", int(req.MinorFn)),
		slog.Int("payloadLen", len(req.Payload)))

	h.mu.Lock()
	dev, ok := h.devices[req.DeviceID]
	queue := h.queues[req.DeviceID]
	h.mu.Unlock()

	if !ok {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "IO request for unknown device",
			slog.Int("deviceID", int(req.DeviceID)))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}
	if queue != nil {
		queue.add(h, req)
		return
	}
	dev.HandleIRP(h, req)
}

// sendIOCompletion sends a DR_DEVICE_IOCOMPLETION PDU.
// Safe to call from multiple goroutines (drive queues, serial reads,
// smartcard operations).
func (h *Handler) sendIOCompletion(deviceID, completionID, ioStatus uint32, outputData []byte) {
	h.log.LogAttrs(context.Background(), slog.LevelDebug, "IO completion",
		slog.Int("deviceID", int(deviceID)),
		slog.Int("completionID", int(completionID)),
		slog.String("ioStatus", fmt.Sprintf("0x%08X", ioStatus)),
		slog.Int("outputLen", len(outputData)))
	for size := int64(len(outputData)); ; {
		if largest := h.largestReply.Load(); size <= largest || h.largestReply.CompareAndSwap(largest, size) {
			break
		}
	}
	const hdr = 16 // shared header(4) + deviceID(4) + completionID(4) + ioStatus(4)
	need := hdr + len(outputData)
	// Allocate per-call — this function is called from multiple goroutines
	// (drive queues, serial read, smart card waits) so a
	// shared buffer races.
	pdu := make([]byte, need)
	binary.LittleEndian.PutUint16(pdu[0:2], ComponentRDPDR)
	binary.LittleEndian.PutUint16(pdu[2:4], PakIDDeviceIOCompletion)
	binary.LittleEndian.PutUint32(pdu[4:8], deviceID)
	binary.LittleEndian.PutUint32(pdu[8:12], completionID)
	binary.LittleEndian.PutUint32(pdu[12:16], ioStatus)
	if len(outputData) > 0 {
		copy(pdu[hdr:], outputData)
	}
	if err := h.sendFn(pdu); err != nil {
		h.log.LogAttrs(context.Background(), slog.LevelError, "send IO completion failed",
			slog.Any("err", err))
	}
}

// irpMajorName returns a human-readable name for an IRP major function code.
func irpMajorName(fn uint32) string {
	switch fn {
	case IrpCreate:
		return "CREATE"
	case IrpClose:
		return "CLOSE"
	case IrpRead:
		return "READ"
	case IrpWrite:
		return "WRITE"
	case IrpDeviceControl:
		return "DEVICE_CONTROL"
	case IrpQueryVolume:
		return "QUERY_VOLUME"
	case IrpSetVolume:
		return "SET_VOLUME"
	case IrpQueryInfo:
		return "QUERY_INFO"
	case IrpSetInfo:
		return "SET_INFO"
	case IrpDirControl:
		return "DIRECTORY_CONTROL"
	case IrpLockControl:
		return "LOCK_CONTROL"
	default:
		return fmt.Sprintf("0x%X", fn)
	}
}

// length32 returns the length of b as a 32-bit field. Callers pass
// names, buffers and lists far below 4 GiB; a longer one is a bug.
func length32[T any](b []T) uint32 {
	n := uint64(len(b))
	if n > math.MaxUint32 {
		panic(fmt.Sprintf("rdpdr: %d bytes for a 32-bit length", n))
	}
	return uint32(n)
}

// encodeUTF16LE encodes s as UTF-16LE, without a BOM or null terminator.
func encodeUTF16LE(s string) []byte {
	runes := utf16.Encode([]rune(s))
	buf := make([]byte, len(runes)*2)
	for i, r := range runes {
		binary.LittleEndian.PutUint16(buf[i*2:], r)
	}
	return buf
}

// decodeUTF16LE decodes UTF-16LE to a string without its trailing nulls.
func decodeUTF16LE(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	n := len(b) / 2
	u16 := make([]uint16, n)
	for i := range n {
		u16[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	// Strip trailing null
	for len(u16) > 0 && u16[len(u16)-1] == 0 {
		u16 = u16[:len(u16)-1]
	}
	return string(utf16.Decode(u16))
}

// EncodeSharedHeader writes a 4-byte RDPDR shared header.
func EncodeSharedHeader(component, packetID uint16) []byte {
	var buf [4]byte
	binary.LittleEndian.PutUint16(buf[0:2], component)
	binary.LittleEndian.PutUint16(buf[2:4], packetID)
	return buf[:]
}
