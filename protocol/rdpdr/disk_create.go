package rdpdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
)

// handleCreate processes IRP_MJ_CREATE.
func (d *DiskDevice) handleCreate(h *Handler, req *IORequest) {
	// DR_CREATE_RSP always requires FileId(4) + Information(1) even on error
	var createOut [5]byte

	// MS-RDPEFS 2.2.1.4.1: DR_CREATE_REQ
	// desiredAccess(4) + allocationSize(8) + fileAttributes(4) + sharedAccess(4) +
	// createDisposition(4) + createOptions(4) + pathLength(4) + path(variable)
	if len(req.Payload) < 32 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, createOut[:])
		return
	}

	desiredAccess := binary.LittleEndian.Uint32(req.Payload[0:4])
	// allocationSize at [4:12]
	// fileAttributes at [12:16]
	// sharedAccess at [16:20]
	createDisposition := binary.LittleEndian.Uint32(req.Payload[20:24])
	createOptions := binary.LittleEndian.Uint32(req.Payload[24:28])
	pathLen := binary.LittleEndian.Uint32(req.Payload[28:32])

	if uint64(pathLen) > uint64(len(req.Payload)-32) {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, createOut[:])
		return
	}

	rdpPath := decodeUTF16LE(req.Payload[32 : 32+pathLen])

	d.log.LogAttrs(context.Background(), slog.LevelDebug, "Create",
		slog.String("path", rdpPath),
		slog.String("desiredAccess", fmt.Sprintf("0x%X", desiredAccess)),
		slog.String("disposition", fmt.Sprintf("0x%X", createDisposition)),
		slog.String("options", fmt.Sprintf("0x%X", createOptions)),
		slog.Bool("deleteOnClose", createOptions&FileDeleteOnClose != 0))

	// Resolve path safely
	localPath, ok := d.resolvePath(rdpPath)
	if !ok {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, createOut[:])
		return
	}

	isDir := createOptions&FileDirectoryFile != 0
	deleteOnClose := createOptions&FileDeleteOnClose != 0
	if deleteOnClose && (d.readOnly || localPath == ".") {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, createOut[:])
		return
	}

	// When neither FILE_DIRECTORY_FILE nor FILE_NON_DIRECTORY_FILE is set,
	// detect the actual type from the filesystem (MS-FSCC behavior).
	if !isDir && createOptions&FileNonDirectoryFile == 0 {
		if fi, serr := d.root.Stat(localPath); serr == nil && fi.IsDir() {
			isDir = true
		}
	}

	// FILE_NON_DIRECTORY_FILE on a directory must fail with STATUS_FILE_IS_A_DIRECTORY.
	if createOptions&FileNonDirectoryFile != 0 {
		if fi, serr := d.root.Stat(localPath); serr == nil && fi.IsDir() {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusFileIsADirectory, createOut[:])
			return
		}
	}

	var f *os.File
	var info uint8
	var err error

	if isDir {
		info, err = d.createDirectory(localPath, createDisposition)
		if err == nil {
			f, err = d.root.Open(localPath)
		}
	} else {
		f, info, err = d.createFile(localPath, createDisposition)
	}

	if err != nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), createOut[:])
		return
	}

	d.mu.Lock()
	// Cap open file handles to prevent fd exhaustion from a buggy/malicious server.
	const maxOpenFiles = 4096
	if len(d.files) >= maxOpenFiles {
		d.mu.Unlock()
		f.Close()
		d.log.LogAttrs(context.Background(), slog.LevelWarn, "open file limit reached", slog.Int("limit", maxOpenFiles))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusTooManyOpenedFiles, createOut[:])
		return
	}
	fileID := d.allocFileID()
	d.files[fileID] = &openFile{
		f:             f,
		path:          localPath,
		isDir:         isDir,
		deleteOnClose: deleteOnClose,
	}
	d.mu.Unlock()

	// Response: fileID(4) + information(1)
	binary.LittleEndian.PutUint32(createOut[0:4], fileID)
	createOut[4] = info
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, createOut[:])
}

// createDirectory handles directory creation for IRP_MJ_CREATE.
func (d *DiskDevice) createDirectory(path string, disposition uint32) (uint8, error) {
	switch disposition {
	case FileOpen:
		fi, err := d.root.Stat(path)
		if err != nil {
			return 0, err
		}
		if !fi.IsDir() {
			return 0, &os.PathError{Op: "open", Path: path, Err: errors.New("not a directory")}
		}
		return FileOpened, nil
	case FileCreate:
		if d.readOnly {
			return 0, os.ErrPermission
		}
		if err := d.root.Mkdir(path, 0755); err != nil {
			return 0, err
		}
		return FileCreated, nil
	case FileOpenIf:
		fi, err := d.root.Stat(path)
		if err == nil && fi.IsDir() {
			return FileOpened, nil
		}
		if d.readOnly {
			return 0, os.ErrPermission
		}
		if err := d.root.MkdirAll(path, 0755); err != nil {
			return 0, err
		}
		return FileCreated, nil
	default:
		return FileOpened, nil
	}
}

// createFile handles file creation for IRP_MJ_CREATE.
func (d *DiskDevice) createFile(path string, disposition uint32) (*os.File, uint8, error) {
	switch disposition {
	case FileOpen:
		f, err := d.root.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			// Try read-only
			f, err = d.root.Open(path)
			if err != nil {
				return nil, 0, err
			}
		}
		return f, FileOpened, nil
	case FileCreate:
		if d.readOnly {
			return nil, 0, os.ErrPermission
		}
		f, err := d.root.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return nil, 0, err
		}
		return f, FileCreated, nil
	case FileOpenIf:
		if d.readOnly {
			f, err := d.root.Open(path)
			if err != nil {
				return nil, 0, os.ErrPermission
			}
			return f, FileOpened, nil
		}
		_, err := d.root.Stat(path)
		if err == nil {
			f, err := d.root.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				return nil, 0, err
			}
			return f, FileOpened, nil
		}
		f, err := d.root.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			return nil, 0, err
		}
		return f, FileCreated, nil
	case FileOverwrite, FileOverwriteIf:
		if d.readOnly {
			return nil, 0, os.ErrPermission
		}
		f, err := d.root.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return nil, 0, err
		}
		return f, FileOverwritten, nil
	case FileSupersede:
		if d.readOnly {
			return nil, 0, os.ErrPermission
		}
		_ = d.root.Remove(path)
		f, err := d.root.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			return nil, 0, err
		}
		return f, FileSuperseded, nil
	default:
		f, err := d.root.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			f, err = d.root.Open(path)
			if err != nil {
				return nil, 0, err
			}
		}
		return f, FileOpened, nil
	}
}

// handleClose processes IRP_MJ_CLOSE.
func (d *DiskDevice) handleClose(h *Handler, req *IORequest) {
	d.mu.Lock()
	of, ok := d.files[req.FileID]
	if ok {
		delete(d.files, req.FileID)
	}
	d.mu.Unlock()

	if ok && of.f != nil {
		of.f.Close()
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "Close",
			slog.String("path", of.path),
			slog.Bool("deleteOnClose", of.deleteOnClose),
			slog.Int("fileID", int(req.FileID)))
		if of.deleteOnClose && !d.readOnly && of.path != "." {
			if err := d.root.Remove(of.path); err != nil {
				d.log.LogAttrs(context.Background(), slog.LevelWarn, "delete on close failed",
					slog.String("path", of.path), slog.Any("err", err))
			} else {
				d.log.LogAttrs(context.Background(), slog.LevelInfo, "deleted",
					slog.String("path", of.path))
			}
		}
	}

	// Response: padding(5)
	var pad [5]byte
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, pad[:])
}
