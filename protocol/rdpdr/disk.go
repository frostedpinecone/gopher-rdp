package rdpdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Windows FILETIME epoch: January 1, 1601 UTC
// Difference between Unix epoch (1970-01-01) and Windows epoch (1601-01-01) in 100ns intervals.
const windowsEpochDiff = 116444736000000000

// DiskDevice represents a redirected local directory.
type DiskDevice struct {
	id       uint32
	name     string
	root     *os.Root // confines filesystem operations to the shared directory
	readOnly bool
	log      *slog.Logger

	mu      sync.Mutex
	files   map[uint32]*openFile
	nextID  uint32
	readBuf []byte // reusable read buffer (avoids per-read allocation)
}

// openFile tracks an open file handle.
type openFile struct {
	f             *os.File
	path          string
	isDir         bool
	deleteOnClose bool

	// Directory enumeration state
	dirEntries []fs.DirEntry
	dirIndex   int
	dirPattern string
	dirStarted bool
}

// ID returns the device ID.
func (d *DiskDevice) ID() uint32 { return d.id }

// Type returns DeviceTypeDisk.
func (d *DiskDevice) Type() uint32 { return DeviceTypeDisk }

// Name returns the device display name.
func (d *DiskDevice) Name() string { return d.name }

// HandleIRP dispatches an I/O request to the appropriate handler.
func (d *DiskDevice) HandleIRP(h *Handler, req *IORequest) {
	switch req.MajorFn {
	case IrpCreate:
		d.handleCreate(h, req)
	case IrpClose:
		d.handleClose(h, req)
	case IrpRead:
		d.handleRead(h, req)
	case IrpWrite:
		d.handleWrite(h, req)
	case IrpQueryInfo:
		d.handleQueryInfo(h, req)
	case IrpSetInfo:
		d.handleSetInfo(h, req)
	case IrpQueryVolume:
		d.handleQueryVolumeInfo(h, req)
	case IrpDirControl:
		switch req.MinorFn {
		case IrpMnQueryDir:
			d.handleQueryDirectory(h, req)
		case IrpMnNotifyDir:
			var notifyOut [4]byte
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, notifyOut[:])
		default:
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
		}
	case IrpLockControl:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, nil)
	case IrpDeviceControl:
		var ioCtl uint32
		if len(req.Payload) >= 12 {
			ioCtl = binary.LittleEndian.Uint32(req.Payload[8:12])
			d.log.LogAttrs(context.Background(), slog.LevelDebug, "DeviceControl",
				slog.String("ioctl", fmt.Sprintf("0x%X", ioCtl)),
				slog.Int("fileID", int(req.FileID)))
		}
		var ctlOut [4]byte // OutputBufferLength = 0
		switch ioCtl {
		case 0x900A8: // FSCTL_GET_REPARSE_POINT — not a reparse point
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotAReparsePoint, ctlOut[:])
		default:
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, ctlOut[:])
		}
	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

// NewDiskDevice creates a new disk device.
func NewDiskDevice(id uint32, name, localPath string, readOnly bool, log *slog.Logger) *DiskDevice {
	root, err := os.OpenRoot(localPath)
	if err != nil {
		log.Error("cannot open redirected drive", "path", localPath, "error", err)
	}
	return &DiskDevice{
		id:       id,
		name:     name,
		root:     root,
		readOnly: readOnly,
		log:      log.With("device", name),
		files:    make(map[uint32]*openFile),
		nextID:   1,
	}
}

// Close releases the root and any outstanding file handles.
func (d *DiskDevice) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, of := range d.files {
		of.f.Close()
		delete(d.files, id)
	}
	if d.root != nil {
		d.root.Close()
	}
}

// resolvePath converts an RDP path to a path relative to the shared root.
// os.Root enforces containment again during each filesystem operation.
func (d *DiskDevice) resolvePath(rdpPath string) (string, bool) {
	p := filepath.Clean(strings.TrimLeft(strings.ReplaceAll(rdpPath, "\\", "/"), "/"))
	if d.root == nil || !filepath.IsLocal(p) {
		return "", false
	}
	_, err := d.root.Stat(p)
	return p, err == nil || errors.Is(err, os.ErrNotExist)
}

// allocFileID returns the next available file handle ID.
// Caller must hold d.mu.
func (d *DiskDevice) allocFileID() uint32 {
	id := d.nextID
	d.nextID++
	return id
}

// osErrToNTStatus maps common os errors to NTSTATUS codes.
func osErrToNTStatus(err error) uint32 {
	if err == nil {
		return StatusSuccess
	}
	if errors.Is(err, os.ErrNotExist) {
		return StatusObjectNameNotFound
	}
	if errors.Is(err, os.ErrExist) {
		return StatusObjectNameCollision
	}
	if errors.Is(err, os.ErrPermission) {
		return StatusAccessDenied
	}
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		if errors.Is(pathErr.Err, errors.New("not a directory")) {
			return StatusNotADirectory
		}
	}
	return StatusUnsuccessful
}
