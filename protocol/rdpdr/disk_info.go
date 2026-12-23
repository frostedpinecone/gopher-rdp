package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"path/filepath"
	"time"
)

// windowsEpochSeconds is the number of seconds from the FILETIME epoch,
// 1601-01-01 UTC, to the Unix epoch.
const windowsEpochSeconds = 11644473600

// maxFiletimeSeconds is the last whole second after 1601 that a FILETIME
// holds as a positive signed count of 100-nanosecond intervals, in the
// year 30828.
const maxFiletimeSeconds = math.MaxInt64/10_000_000 - 1

// withLength prefixes buf with its 32-bit Length, as query responses
// carry it (MS-RDPEFS 2.2.3.4).
func withLength(buf []byte) []byte {
	return append(binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(buf)), length32(buf)), buf...)
}

// handleQueryVolumeInfo processes IRP_MJ_QUERY_VOLUME_INFORMATION.
func (d *DiskDevice) handleQueryVolumeInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryVolume",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("fileID", int(req.FileID)))
	buf, ok := d.volumeInformation(infoClass)
	if !ok {
		replyZeroed(h, req, StatusNotSupported, lengthField)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(buf))
}

// volumeInformation returns the drive's volume information in the given
// class (MS-FSCC 2.5), or false for a class the drive does not answer.
// The sizes describe a 4 GiB volume with 2 GiB free.
func (d *DiskDevice) volumeInformation(class uint32) ([]byte, bool) {
	le := binary.LittleEndian
	switch class {
	case FileFsVolumeInformation:
		// VolumeCreationTime, VolumeSerialNumber, VolumeLabelLength,
		// SupportsObjects and VolumeLabel; MS-RDPEFS 2.2.3.3.6 leaves out
		// the Reserved byte.
		label := encodeUTF16LE(d.name)
		buf := le.AppendUint32(le.AppendUint32(make([]byte, 8), 0x12345678), length32(label))
		return append(append(buf, 0), label...), true
	case FileFsSizeInformation:
		// TotalAllocationUnits, AvailableAllocationUnits,
		// SectorsPerAllocationUnit and BytesPerSector.
		buf := le.AppendUint64(le.AppendUint64(nil, 1<<20), 512<<10)
		return le.AppendUint32(le.AppendUint32(buf, 8), 512), true
	case FileFsFullSizeInformation:
		// TotalAllocationUnits, CallerAvailableAllocationUnits,
		// ActualAvailableAllocationUnits, SectorsPerAllocationUnit and BytesPerSector.
		buf := le.AppendUint64(le.AppendUint64(le.AppendUint64(nil, 1<<20), 512<<10), 512<<10)
		return le.AppendUint32(le.AppendUint32(buf, 8), 512), true
	case FileFsAttributeInformation:
		// FILE_CASE_SENSITIVE_SEARCH, FILE_CASE_PRESERVED_NAMES and
		// FILE_UNICODE_ON_DISK; MaximumComponentNameLength; the name.
		name := encodeUTF16LE("FAT32")
		buf := le.AppendUint32(le.AppendUint32(le.AppendUint32(nil, 0x7), 260), length32(name))
		return append(buf, name...), true
	case FileFsDeviceInformation:
		// FILE_DEVICE_DISK, without FILE_REMOTE_DEVICE.
		return le.AppendUint32(le.AppendUint32(nil, 0x7), 0), true
	default:
		return nil, false
	}
}

// handleQueryInfo processes IRP_MJ_QUERY_INFORMATION.
func (d *DiskDevice) handleQueryInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryInfo",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("fileID", int(req.FileID)))

	of, ok := d.file(req.FileID)
	if !ok {
		replyZeroed(h, req, StatusNoSuchFile, lengthField)
		return
	}
	fi, err := of.f.Stat()
	if err != nil {
		replyZeroed(h, req, osErrToNTStatus(err), lengthField)
		return
	}
	buf, ok := fileInformation(infoClass, filepath.Base(of.path), fi, of.deleteOnClose)
	if !ok {
		replyZeroed(h, req, StatusNotSupported, lengthField)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, withLength(buf))
}

// fileInformation returns the information in the given class (MS-FSCC 2.4)
// of the open file fi, now called name, or false for a class the drive does
// not answer.
// MS-RDPEFS 2.2.3.3.8 leaves out the Reserved fields of
// FileBasicInformation and FileStandardInformation.
func fileInformation(class uint32, name string, fi fs.FileInfo, deletePending bool) ([]byte, bool) {
	le := binary.LittleEndian
	switch class {
	case FileBasicInformation:
		// CreationTime, LastAccessTime, LastWriteTime, ChangeTime and FileAttributes.
		ft := timeToFiletime(fi.ModTime())
		buf := le.AppendUint64(le.AppendUint64(le.AppendUint64(le.AppendUint64(nil, ft), ft), ft), ft)
		return le.AppendUint32(buf, fileInfoToAttributes(name, fi)), true
	case FileStandardInformation:
		// AllocationSize, EndOfFile, NumberOfLinks, DeletePending and Directory.
		size := fileSize(fi)
		buf := le.AppendUint32(le.AppendUint64(le.AppendUint64(nil, allocationSize(size)), size), 1)
		return append(buf, boolByte(deletePending), boolByte(fi.IsDir())), true
	case FileAttributeTagInformation:
		// FileAttributes and ReparseTag.
		return le.AppendUint32(le.AppendUint32(nil, fileInfoToAttributes(name, fi)), 0), true
	default:
		return nil, false
	}
}

// fileSize returns the size the server sees for a file: 0 for a directory.
func fileSize(fi fs.FileInfo) uint64 {
	size := fi.Size()
	if fi.IsDir() || size < 0 {
		return 0
	}
	return uint64(size)
}

// allocationSize rounds a file size up to whole 4 KiB clusters.
func allocationSize(size uint64) uint64 {
	return (size + 4095) &^ 4095
}

// boolByte returns 1 for true and 0 for false.
func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// handleSetInfo processes IRP_MJ_SET_INFORMATION:
// DR_DRIVE_SET_INFORMATION_REQ's FsInformationClass, Length, 24 bytes of
// padding and SetBuffer (MS-RDPEFS 2.2.3.3.9). A request with part of
// SetBuffer missing changes nothing. The reply's Length equals the
// request's, as MS-RDPEFS 2.2.3.4.9 requires, whatever the status.
func (d *DiskDevice) handleSetInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 8 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])
	setLen := binary.LittleEndian.Uint32(req.Payload[4:8])
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "SetInfo",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("setLen", int(setLen)),
		slog.Int("setDataLen", max(len(req.Payload)-32, 0)),
		slog.Int("fileID", int(req.FileID)))
	status := StatusInvalidParameter
	if setData, ok := requestData(req.Payload, 4); ok {
		status = d.setInformation(req.FileID, infoClass, setData)
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, status, binary.LittleEndian.AppendUint32(nil, setLen))
}

// setInformation applies one set information request and returns its
// status. New timestamps are acknowledged but not applied.
func (d *DiskDevice) setInformation(fileID, class uint32, data []byte) uint32 {
	of, ok := d.file(fileID)
	if !ok {
		return StatusNoSuchFile
	}
	switch class {
	case FileEndOfFileInformation:
		return d.setEndOfFile(of, data)
	case FileAllocationInformation:
		return d.setAllocation(of, data)
	case FileDispositionInformation:
		return d.setDeletePending(of, data)
	case FileRenameInformation:
		return d.rename(of, data)
	case FileBasicInformation:
		if len(data) < 36 { // four timestamps and FileAttributes
			return StatusInvalidParameter
		}
		return StatusSuccess
	default:
		return StatusNotSupported
	}
}

// setEndOfFile truncates or extends a file to FILE_END_OF_FILE_INFORMATION's
// EndOfFile, which must fit an int64.
func (d *DiskDevice) setEndOfFile(of *openFile, data []byte) uint32 {
	if d.readOnly {
		return StatusAccessDenied
	}
	if len(data) < 8 {
		return StatusInvalidParameter
	}
	size := binary.LittleEndian.Uint64(data[0:8])
	if size > math.MaxInt64 {
		return StatusInvalidParameter
	}
	return osErrToNTStatus(of.f.Truncate(int64(size)))
}

// setAllocation applies FILE_ALLOCATION_INFORMATION's AllocationSize as
// MS-FSA 2.1.5.15.1 describes: a file longer than that many whole clusters
// is cut to fit, and any other file keeps its length. No space is reserved
// for a larger size.
func (d *DiskDevice) setAllocation(of *openFile, data []byte) uint32 {
	if d.readOnly {
		return StatusAccessDenied
	}
	if len(data) < 8 {
		return StatusInvalidParameter
	}
	size := binary.LittleEndian.Uint64(data[0:8])
	fi, err := of.f.Stat()
	if err != nil {
		return osErrToNTStatus(err)
	}
	clusters := allocationSize(size)
	if fi.IsDir() || size > math.MaxInt64 || clusters > math.MaxInt64 {
		return StatusInvalidParameter
	}
	if fileSize(fi) > clusters {
		return osErrToNTStatus(of.f.Truncate(int64(clusters)))
	}
	return StatusSuccess
}

// setDeletePending sets FILE_DISPOSITION_INFORMATION's DeletePending: the
// file is deleted when it is closed. An empty buffer marks the file for
// deletion, as Windows sends it for directories. The share's root cannot
// be deleted, nor a file that is no longer at its path.
func (d *DiskDevice) setDeletePending(of *openFile, data []byte) uint32 {
	if d.readOnly || of.path == "." {
		return StatusAccessDenied
	}
	pending := len(data) == 0 || data[0] != 0
	if pending {
		if err := d.checkPath(of); err != nil {
			return osErrToNTStatus(err)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	of.deleteOnClose = pending
	return StatusSuccess
}

// rename moves a file to RDP_FILE_RENAME_INFORMATION's FileName
// (MS-RDPEFS 2.2.3.3.9.1): ReplaceIfExists(1), RootDirectory(1),
// FileNameLength(4) and FileName. Without ReplaceIfExists an existing
// target fails with STATUS_OBJECT_NAME_COLLISION (MS-FSCC 2.4.37). A file
// that is no longer at its path is not renamed.
func (d *DiskDevice) rename(of *openFile, data []byte) uint32 {
	if d.readOnly || of.path == "." {
		return StatusAccessDenied
	}
	if len(data) < 6 {
		return StatusInvalidParameter
	}
	nameLen := binary.LittleEndian.Uint32(data[2:6])
	if int64(nameLen) > int64(len(data)-6) {
		return StatusInvalidParameter
	}
	newPath, ok := d.resolvePath(decodeUTF16LE(data[6 : 6+nameLen]))
	if !ok {
		return StatusAccessDenied
	}
	if data[0] == 0 && newPath != of.path {
		if _, err := d.root.Lstat(newPath); err == nil {
			return StatusObjectNameCollision
		}
	}
	if err := d.checkPath(of); err != nil {
		return osErrToNTStatus(err)
	}
	if err := d.root.Rename(of.path, newPath); err != nil {
		return osErrToNTStatus(err)
	}
	d.moveOpenFiles(of.path, newPath)
	return StatusSuccess
}

// timeToFiletime converts t to a FILETIME: 100-nanosecond intervals since
// 1601-01-01 UTC. It works from seconds, since UnixNano overflows outside
// the years 1678 to 2262. The zero time, and times a FILETIME cannot
// hold, before 1601 or after 30828, become 0.
func timeToFiletime(t time.Time) uint64 {
	secs := t.Unix() + windowsEpochSeconds
	ticks := secs*10_000_000 + int64(t.Nanosecond()/100)
	if t.IsZero() || secs > maxFiletimeSeconds || ticks < 0 {
		return 0
	}
	return uint64(ticks)
}

// fileInfoToAttributes converts an [fs.FileInfo] to NT file attributes.
// The name is passed separately, since an open file's information keeps the
// name it was opened with.
func fileInfoToAttributes(name string, fi fs.FileInfo) uint32 {
	attrs := uint32(0)
	if fi.IsDir() {
		attrs |= FileAttrDirectory
	}
	if fi.Mode()&0200 == 0 {
		attrs |= FileAttrReadOnly
	}
	if isHidden(name, fi) {
		attrs |= FileAttrHidden
	}
	if attrs == 0 {
		attrs = FileAttrNormal
	}
	return attrs
}
