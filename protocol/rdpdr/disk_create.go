package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
)

// maxOpenFiles caps the file handles a server can hold open, so that a
// buggy or hostile server cannot exhaust the client's file descriptors.
const maxOpenFiles = 4096

// createRequest holds the fields of a DR_CREATE_REQ (MS-RDPEFS 2.2.1.4.1)
// that the drive uses.
type createRequest struct {
	desiredAccess, sharedAccess, disposition, options uint32
	path                                              string
}

// parseCreate reads a DR_CREATE_REQ after its DeviceIoRequest header:
// DesiredAccess(4), AllocationSize(8), FileAttributes(4), SharedAccess(4),
// CreateDisposition(4), CreateOptions(4), PathLength(4) and Path.
func parseCreate(p []byte) (createRequest, bool) {
	if len(p) < 32 {
		return createRequest{}, false
	}
	pathLen := binary.LittleEndian.Uint32(p[28:32])
	if int64(pathLen) > int64(len(p)-32) {
		return createRequest{}, false
	}
	return createRequest{
		desiredAccess: binary.LittleEndian.Uint32(p[0:4]),
		sharedAccess:  binary.LittleEndian.Uint32(p[16:20]),
		disposition:   binary.LittleEndian.Uint32(p[20:24]),
		options:       binary.LittleEndian.Uint32(p[24:28]),
		path:          decodeUTF16LE(p[32 : 32+pathLen]),
	}, true
}

// handleCreate processes IRP_MJ_CREATE. DR_CREATE_RSP carries FileId(4)
// and Information(1) even when the create fails.
func (d *DiskDevice) handleCreate(h *Handler, req *IORequest) {
	cr, ok := parseCreate(req.Payload)
	if !ok {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	deleteOnClose := cr.options&FileDeleteOnClose != 0
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "Create",
		slog.String("path", cr.path),
		slog.String("desiredAccess", fmt.Sprintf("0x%X", cr.desiredAccess)),
		slog.String("sharedAccess", fmt.Sprintf("0x%X", cr.sharedAccess)),
		slog.String("disposition", fmt.Sprintf("0x%X", cr.disposition)),
		slog.String("options", fmt.Sprintf("0x%X", cr.options)),
		slog.Bool("deleteOnClose", deleteOnClose))

	localPath, ok := d.resolvePath(cr.path)
	if !ok || (deleteOnClose && (d.readOnly || localPath == ".")) {
		replyZeroed(h, req, StatusAccessDenied, lengthAndPadding)
		return
	}
	existing, err := d.root.Stat(localPath)
	exists := err == nil
	isDir, status := openType(exists && existing.IsDir(), cr.options)
	if status != StatusSuccess {
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	// Opening can create or empty a file, so the checks come first. A create
	// that only makes new files fails by itself when there is one.
	claim := cr.claim(exists, d.readOnly)
	if exists && cr.disposition != FileCreate && d.inUse(existing, claim) {
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "file in use", slog.String("path", localPath))
		replyZeroed(h, req, StatusSharingViolation, lengthAndPadding)
		return
	}
	if d.atOpenLimit() {
		d.log.LogAttrs(context.Background(), slog.LevelWarn, "open file limit reached", slog.Int("limit", maxOpenFiles))
		replyZeroed(h, req, StatusTooManyOpenedFiles, lengthAndPadding)
		return
	}
	f, info, err := d.open(localPath, isDir, cr.disposition)
	if err != nil {
		replyZeroed(h, req, osErrToNTStatus(err), lengthAndPadding)
		return
	}
	of := &openFile{f: f, path: localPath, claim: claim, deleteOnClose: deleteOnClose}
	if of.id, err = f.Stat(); err != nil {
		d.closeFile(of)
		replyZeroed(h, req, osErrToNTStatus(err), lengthAndPadding)
		return
	}
	fileID := d.register(of)
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, fileID), info))
}

// openType reports whether a create opens a directory: when its options say so,
// or when they say neither and the share holds a directory there, existingDir
// (MS-FSCC). A directory opened as a file fails with
// STATUS_FILE_IS_A_DIRECTORY.
func openType(existingDir bool, options uint32) (isDir bool, status uint32) {
	nonDir := options&FileNonDirectoryFile != 0
	if nonDir && existingDir {
		return false, StatusFileIsADirectory
	}
	return options&FileDirectoryFile != 0 || (!nonDir && existingDir), StatusSuccess
}

// open opens or creates path as a directory or a file, as disposition
// asks, and returns the Information value for the reply.
func (d *DiskDevice) open(path string, isDir bool, disposition uint32) (*os.File, uint8, error) {
	if !isDir {
		return d.createFile(path, disposition)
	}
	info, err := d.createDirectory(path, disposition)
	if err != nil {
		return nil, 0, err
	}
	f, err := d.root.Open(path)
	return f, info, err
}

// atOpenLimit reports whether maxOpenFiles files are open. Requests are
// handled one at a time, so a create that passes this check has room for
// its file until it registers it.
func (d *DiskDevice) atOpenLimit() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.files) >= maxOpenFiles
}

// register stores an open file under a new file ID.
func (d *DiskDevice) register(of *openFile) uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	id := d.allocFileID()
	d.files[id] = of
	return id
}

// createDirectory handles a directory open for IRP_MJ_CREATE. Any
// disposition other than open, create and open-if opens the directory.
func (d *DiskDevice) createDirectory(path string, disposition uint32) (uint8, error) {
	switch disposition {
	case FileOpen:
		fi, err := d.root.Stat(path)
		if err != nil {
			return 0, err
		}
		if !fi.IsDir() {
			return 0, &os.PathError{Op: "open", Path: path, Err: errNotDirectory}
		}
		return FileOpened, nil
	case FileCreate:
		return d.makeDirectory(path, d.root.Mkdir)
	case FileOpenIf:
		if fi, err := d.root.Stat(path); err == nil && fi.IsDir() {
			return FileOpened, nil
		}
		return d.makeDirectory(path, d.root.MkdirAll)
	default:
		return FileOpened, nil
	}
}

// makeDirectory creates a directory with mkdir unless the drive is read-only.
func (d *DiskDevice) makeDirectory(path string, mkdir func(string, fs.FileMode) error) (uint8, error) {
	if d.readOnly {
		return 0, os.ErrPermission
	}
	if err := mkdir(path, 0o755); err != nil {
		return 0, err
	}
	return FileCreated, nil
}

// createFile handles a file open for IRP_MJ_CREATE, with each
// disposition's MS-SMB2 meaning. FILE_OPEN and any unknown disposition
// open an existing file.
func (d *DiskDevice) createFile(path string, disposition uint32) (*os.File, uint8, error) {
	_, statErr := d.root.Stat(path)
	exists := statErr == nil
	switch disposition {
	case FileCreate:
		return d.openWritable(path, os.O_CREATE|os.O_EXCL, FileCreated)
	case FileOpenIf:
		if exists {
			return d.openExisting(path)
		}
		return d.openWritable(path, os.O_CREATE, FileCreated)
	case FileOverwrite:
		return d.openWritable(path, os.O_TRUNC, FileOverwritten)
	case FileOverwriteIf:
		if exists {
			return d.openWritable(path, os.O_TRUNC, FileOverwritten)
		}
		return d.openWritable(path, os.O_CREATE, FileCreated)
	case FileSupersede:
		if exists {
			return d.openWritable(path, os.O_CREATE|os.O_TRUNC, FileSuperseded)
		}
		return d.openWritable(path, os.O_CREATE, FileCreated)
	default:
		return d.openExisting(path)
	}
}

// openExisting opens an existing file for reading and writing or, on a
// read-only drive or when the file cannot be written, for reading.
func (d *DiskDevice) openExisting(path string) (*os.File, uint8, error) {
	if !d.readOnly {
		if f, err := d.root.OpenFile(path, os.O_RDWR, 0); err == nil {
			return f, FileOpened, nil
		}
	}
	f, err := d.root.Open(path)
	if err != nil {
		return nil, 0, err
	}
	return f, FileOpened, nil
}

// openWritable opens path for reading and writing with the extra flags and
// returns info as the Information value, unless the drive is read-only.
func (d *DiskDevice) openWritable(path string, flags int, info uint8) (*os.File, uint8, error) {
	if d.readOnly {
		return nil, 0, os.ErrPermission
	}
	f, err := d.root.OpenFile(path, os.O_RDWR|flags, 0o644)
	if err != nil {
		return nil, 0, err
	}
	return f, info, nil
}

// handleClose processes IRP_MJ_CLOSE, deleting a file marked for
// deletion if it is still at its path, and releasing its locks.
// DR_CLOSE_RSP carries 5 bytes of padding.
func (d *DiskDevice) handleClose(h *Handler, req *IORequest) {
	d.mu.Lock()
	of, ok := d.files[req.FileID]
	delete(d.files, req.FileID)
	d.mu.Unlock()

	if ok && of.f != nil {
		if of.deleteOnClose && !d.readOnly && of.path != "." {
			d.closeAndRemove(of)
		} else {
			d.closeFile(of)
		}
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "Close",
			slog.String("path", of.path),
			slog.Bool("deleteOnClose", of.deleteOnClose),
			slog.Int("fileID", int(req.FileID)))
		d.releaseLocks(of)
	}
	replyZeroed(h, req, StatusSuccess, lengthAndPadding)
}

// closeAndRemove closes an open file and deletes it, unless its path no
// longer leads to it, and logs the outcome.
func (d *DiskDevice) closeAndRemove(of *openFile) {
	err := d.checkPath(of)
	d.closeFile(of)
	if err == nil {
		err = d.root.Remove(of.path)
	}
	if err != nil {
		d.log.LogAttrs(context.Background(), slog.LevelWarn, "delete on close failed",
			slog.String("path", of.path), slog.Any("err", err))
		return
	}
	d.log.LogAttrs(context.Background(), slog.LevelInfo, "deleted", slog.String("path", of.path))
}
