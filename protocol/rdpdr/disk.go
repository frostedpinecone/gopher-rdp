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
	"syscall"
)

// Sizes of the fixed fields that follow the DR_DEVICE_IOCOMPLETION
// header of a drive response (MS-RDPEFS 2.2.3.4). A failed request's
// reply still carries them, zeroed.
const (
	// lengthField is a 4-byte Length: read, query information and query
	// volume information responses.
	lengthField = 4
	// lengthAndPadding is a Length and a byte of padding: write and query
	// directory responses. Create, close and lock responses also carry
	// five bytes.
	lengthAndPadding = 5
)

// fsctlGetReparsePoint is FSCTL_GET_REPARSE_POINT, which the drive answers
// with STATUS_NOT_A_REPARSE_POINT.
const fsctlGetReparsePoint = 0x900A8

// errNotDirectory reports opening as a directory something that is not one.
var errNotDirectory = errors.New("not a directory")

// errReplaced reports that an open file's path now leads to another file,
// as after a local program renamed the open one and saved a new one.
var errReplaced = fmt.Errorf("the path now holds another file: %w", fs.ErrPermission)

// DiskDevice represents a redirected local directory.
type DiskDevice struct {
	id       uint32
	name     string
	root     *os.Root // confines filesystem operations to the shared directory
	readOnly bool
	log      *slog.Logger

	mu          sync.Mutex
	files       map[uint32]*openFile
	nextID      uint32
	readBuf     []byte // reusable read buffer (avoids per-read allocation)
	listingRoom int    // bytes available to directory searches on this drive

	locks     []byteLock    // the locked ranges of every open file
	lockWaits []lockRequest // lock requests waiting for a range, oldest first
}

// openFile tracks an open file handle.
type openFile struct {
	f             *os.File
	path          string      // where the server last knew the file; see checkPath
	id            fs.FileInfo // the file as opened, which identifies it for the sharing check
	claim         shareClaim
	deleteOnClose bool

	// Directory searches share a budget. The drive queue runs one
	// request at a time and closes the drive after the last request.
	dirEntries []string
	dirBytes   int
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
			replyZeroed(h, req, StatusNotSupported, lengthField)
		default:
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
		}
	case IrpLockControl:
		d.handleLock(h, req)
	case IrpDeviceControl:
		d.handleDeviceControl(h, req)
	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

// handleDeviceControl answers IRP_MJ_DEVICE_CONTROL with no output:
// STATUS_NOT_A_REPARSE_POINT for FSCTL_GET_REPARSE_POINT and success for
// any other control code.
func (d *DiskDevice) handleDeviceControl(h *Handler, req *IORequest) {
	var ioCtl uint32
	if len(req.Payload) >= 12 {
		ioCtl = binary.LittleEndian.Uint32(req.Payload[8:12])
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "DeviceControl",
			slog.String("ioctl", fmt.Sprintf("0x%X", ioCtl)),
			slog.Int("fileID", int(req.FileID)))
	}
	status := StatusSuccess
	if ioCtl == fsctlGetReparsePoint {
		status = StatusNotAReparsePoint
	}
	replyZeroed(h, req, status, lengthField) // OutputBufferLength = 0
}

// NewDiskDevice creates a new disk device.
func NewDiskDevice(id uint32, name, localPath string, readOnly bool, log *slog.Logger) *DiskDevice {
	root, err := os.OpenRoot(localPath)
	if err != nil {
		log.Error("cannot open redirected drive", "path", localPath, "error", err)
	}
	return &DiskDevice{
		id:          id,
		name:        name,
		root:        root,
		readOnly:    readOnly,
		log:         log.With("device", name),
		files:       make(map[uint32]*openFile),
		nextID:      1,
		listingRoom: maxListingBytes,
	}
}

// Close releases the root and any outstanding file handles with their
// locks, logging the handles that fail to close. The session is over, so
// lock requests still waiting get no answer.
func (d *DiskDevice) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.locks, d.lockWaits = nil, nil
	for id, of := range d.files {
		d.closeFile(of)
		delete(d.files, id)
	}
	if d.root != nil {
		if err := d.root.Close(); err != nil {
			d.log.LogAttrs(context.Background(), slog.LevelWarn, "close drive root failed", slog.Any("err", err))
		}
	}
}

// closeFile closes an open file's handle and logs a failure: the server
// has no reply waiting for it.
func (d *DiskDevice) closeFile(of *openFile) {
	d.endListing(of)
	if err := of.f.Close(); err != nil {
		d.log.LogAttrs(context.Background(), slog.LevelWarn, "close file failed",
			slog.String("path", of.path), slog.Any("err", err))
	}
}

// file returns the open file with the given ID.
func (d *DiskDevice) file(id uint32) (*openFile, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	of, ok := d.files[id]
	return of, ok && of.f != nil
}

// checkPath returns an error unless of's path still leads to the open file.
// A rename or removal acts on the path, and a local program may have moved
// the file or put another one there. The open handle keeps the file's
// identity from being reused, so call this before closing it. A local change
// between this check and the operation that follows goes unnoticed.
func (d *DiskDevice) checkPath(of *openFile) error {
	opened, err := of.f.Stat()
	if err != nil {
		return err
	}
	current, err := d.root.Stat(of.path)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, current) {
		return errReplaced
	}
	return nil
}

// moveOpenFiles updates the paths of the open files at oldPath, and of
// those below it when it is a directory, after its rename to newPath.
func (d *DiskDevice) moveOpenFiles(oldPath, newPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, of := range d.files {
		if of.path == oldPath {
			of.path = newPath
		} else if rest, ok := strings.CutPrefix(of.path, oldPath+string(filepath.Separator)); ok {
			of.path = filepath.Join(newPath, rest)
		}
	}
}

// requestData returns the data that follows the 32 bytes of fixed fields
// and padding of a write or set information request (MS-RDPEFS 2.2.1.4.4
// and 2.2.3.3.9). The 32-bit field at offset at declares its size: data
// past that is left out, and requestData returns false when some of it, or
// of the fixed fields, is missing.
func requestData(payload []byte, at int) ([]byte, bool) {
	if len(payload) < 32 {
		return nil, false
	}
	length, data := binary.LittleEndian.Uint32(payload[at:at+4]), payload[32:]
	if int64(length) > int64(len(data)) {
		return nil, false
	}
	return data[:length], true
}

// replyZeroed answers req with status and size zero bytes: the fixed
// fields of its response, which a failed request still carries.
func replyZeroed(h *Handler, req *IORequest, status uint32, size int) {
	h.sendIOCompletion(req.DeviceID, req.CompletionID, status, make([]byte, size))
}

// resolvePath converts an RDP path to a path relative to the shared root.
// [os.Root] enforces containment again during each filesystem operation.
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
	switch {
	case err == nil:
		return StatusSuccess
	case errors.Is(err, os.ErrNotExist):
		return StatusObjectNameNotFound
	case errors.Is(err, os.ErrExist):
		return StatusObjectNameCollision
	case errors.Is(err, os.ErrPermission):
		return StatusAccessDenied
	case errors.Is(err, errListingLimit):
		return StatusInsufficientResources
	case errors.Is(err, errNotDirectory), errors.Is(err, syscall.ENOTDIR):
		return StatusNotADirectory
	case errors.Is(err, syscall.EISDIR):
		// Windows answers a read or write of a directory this way.
		return StatusInvalidDeviceRequest
	default:
		return StatusUnsuccessful
	}
}
