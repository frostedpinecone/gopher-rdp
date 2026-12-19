package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log/slog"
	"time"
)

// handleQueryVolumeInfo processes IRP_MJ_QUERY_VOLUME_INFORMATION.
func (d *DiskDevice) handleQueryVolumeInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 4 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])

	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryVolume",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("fileID", int(req.FileID)))

	switch infoClass {
	case FileFsVolumeInformation:
		// MS-FSCC 2.5.9: Length(4) + VolumeCreationTime(8) + VolumeSerialNumber(4) +
		// VolumeLabelLength(4) + SupportsObjects(1) + VolumeLabel(variable)
		label := encodeUTF16LE(d.name)
		const hdr = 17 // no padding between SupportsObjects and VolumeLabel
		out := make([]byte, 4+hdr+len(label))
		binary.LittleEndian.PutUint32(out[0:4], uint32(hdr+len(label)))
		binary.LittleEndian.PutUint32(out[12:16], 0x12345678) // serial
		binary.LittleEndian.PutUint32(out[16:20], uint32(len(label)))
		copy(out[4+hdr:], label)
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out)

	case FileFsSizeInformation:
		// MS-FSCC 2.5.8: Length(4) + TotalAllocationUnits(8) + AvailableAllocationUnits(8) +
		// SectorsPerAllocationUnit(4) + BytesPerSector(4)
		var out [4 + 24]byte
		binary.LittleEndian.PutUint32(out[0:4], 24)
		binary.LittleEndian.PutUint64(out[4:12], 1024*1024) // total ~1TB
		binary.LittleEndian.PutUint64(out[12:20], 512*1024) // available ~512GB
		binary.LittleEndian.PutUint32(out[20:24], 8)        // sectors per unit
		binary.LittleEndian.PutUint32(out[24:28], 512)      // bytes per sector
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileFsFullSizeInformation:
		// MS-FSCC 2.5.4: Length(4) + TotalAllocationUnits(8) + CallerAvailable(8) +
		// ActualAvailable(8) + SectorsPerAllocationUnit(4) + BytesPerSector(4)
		var out [4 + 32]byte
		binary.LittleEndian.PutUint32(out[0:4], 32)
		binary.LittleEndian.PutUint64(out[4:12], 1024*1024)
		binary.LittleEndian.PutUint64(out[12:20], 512*1024)
		binary.LittleEndian.PutUint64(out[20:28], 512*1024)
		binary.LittleEndian.PutUint32(out[28:32], 8)
		binary.LittleEndian.PutUint32(out[32:36], 512)
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileFsAttributeInformation:
		// MS-FSCC 2.5.1: Length(4) + FileSystemAttributes(4) + MaxComponentNameLen(4) +
		// FileSystemNameLength(4) + FileSystemName(variable)
		fsName := encodeUTF16LE("FAT32")
		const hdr = 12
		out := make([]byte, 4+hdr+len(fsName))
		binary.LittleEndian.PutUint32(out[0:4], uint32(hdr+len(fsName)))
		// CASE_SENSITIVE_SEARCH | CASE_PRESERVED_NAMES | UNICODE_ON_DISK
		binary.LittleEndian.PutUint32(out[4:8], 0x00000007)
		binary.LittleEndian.PutUint32(out[8:12], 260) // max component name length
		binary.LittleEndian.PutUint32(out[12:16], uint32(len(fsName)))
		copy(out[4+hdr:], fsName)
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out)

	case FileFsDeviceInformation:
		// MS-FSCC 2.5.10: Length(4) + DeviceType(4) + Characteristics(4)
		var out [4 + 8]byte
		binary.LittleEndian.PutUint32(out[0:4], 8)
		binary.LittleEndian.PutUint32(out[4:8], 0x00000007) // FILE_DEVICE_DISK
		// Characteristics = 0 (no FILE_REMOTE_DEVICE)
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

// handleQueryInfo processes IRP_MJ_QUERY_INFORMATION.
func (d *DiskDevice) handleQueryInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 4 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])

	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryInfo",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("fileID", int(req.FileID)))

	d.mu.Lock()
	of, ok := d.files[req.FileID]
	d.mu.Unlock()

	if !ok {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}

	fi, err := d.root.Stat(of.path)
	if err != nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), nil)
		return
	}

	switch infoClass {
	case FileBasicInformation:
		// MS-FSCC 2.4.7: CreationTime(8) + LastAccessTime(8) + LastWriteTime(8) +
		// ChangeTime(8) + FileAttributes(4) = 36 bytes
		const basicInfoLen = 36
		var out [4 + basicInfoLen]byte
		binary.LittleEndian.PutUint32(out[0:4], basicInfoLen)
		ft := timeToFiletime(fi.ModTime())
		binary.LittleEndian.PutUint64(out[4:12], ft)  // creation time
		binary.LittleEndian.PutUint64(out[12:20], ft) // last access
		binary.LittleEndian.PutUint64(out[20:28], ft) // last write
		binary.LittleEndian.PutUint64(out[28:36], ft) // change time
		binary.LittleEndian.PutUint32(out[36:40], fileInfoToAttributes(fi))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileStandardInformation:
		// MS-FSCC 2.4.41: AllocationSize(8) + EndOfFile(8) + NumberOfLinks(4) +
		// DeletePending(1) + Directory(1) = 22 bytes
		const stdInfoLen = 22
		var out [4 + stdInfoLen]byte
		binary.LittleEndian.PutUint32(out[0:4], stdInfoLen)
		if !fi.IsDir() {
			size := fi.Size()
			allocSize := (size + 4095) &^ 4095
			binary.LittleEndian.PutUint64(out[4:12], uint64(allocSize))
			binary.LittleEndian.PutUint64(out[12:20], uint64(size))
		}
		binary.LittleEndian.PutUint32(out[20:24], 1) // number of links
		if of.deleteOnClose {
			out[24] = 1
		}
		if fi.IsDir() {
			out[25] = 1
		}
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileAttributeTagInformation:
		// MS-FSCC 2.4.6: Length(4) + FileAttributes(4) + ReparseTag(4)
		var out [4 + 8]byte
		binary.LittleEndian.PutUint32(out[0:4], 8)
		binary.LittleEndian.PutUint32(out[4:8], fileInfoToAttributes(fi))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

// handleSetInfo processes IRP_MJ_SET_INFORMATION.
func (d *DiskDevice) handleSetInfo(h *Handler, req *IORequest) {
	if len(req.Payload) < 8 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])
	var setLen uint32
	if len(req.Payload) >= 8 {
		setLen = binary.LittleEndian.Uint32(req.Payload[4:8])
	}
	// padding at [8:32], SetBuffer at [32:]
	var setData []byte
	if len(req.Payload) > 32 {
		setData = req.Payload[32:]
	}

	d.log.LogAttrs(context.Background(), slog.LevelDebug, "SetInfo",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Int("setLen", int(setLen)),
		slog.Int("setDataLen", len(setData)),
		slog.Int("fileID", int(req.FileID)))

	d.mu.Lock()
	of, ok := d.files[req.FileID]
	d.mu.Unlock()

	if !ok {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}

	switch infoClass {
	case FileEndOfFileInformation:
		if d.readOnly {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, nil)
			return
		}
		if len(setData) < 8 {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
			return
		}
		newSize := int64(binary.LittleEndian.Uint64(setData[0:8]))
		if err := of.f.Truncate(newSize); err != nil {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), nil)
			return
		}
		var out [4]byte
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileDispositionInformation:
		if d.readOnly || of.path == "." {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, nil)
			return
		}
		d.mu.Lock()
		if len(setData) >= 1 {
			of.deleteOnClose = setData[0] != 0
		} else {
			// Empty SetBuffer means "mark for deletion" (MS-RDPEFS directory delete pattern).
			of.deleteOnClose = true
		}
		d.mu.Unlock()
		var out [4]byte
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileRenameInformation:
		if d.readOnly || of.path == "." {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, nil)
			return
		}
		// MS-FSCC 2.4.34: ReplaceIfExists(1) + RootDirectory(1) + FileNameLength(4) + FileName(variable)
		if len(setData) < 6 {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
			return
		}
		// replaceIfExists := setData[0]
		nameLen := binary.LittleEndian.Uint32(setData[2:6])
		if uint64(nameLen) > uint64(len(setData)-6) {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
			return
		}
		newRdpPath := decodeUTF16LE(setData[6 : 6+nameLen])
		newPath, ok := d.resolvePath(newRdpPath)
		if !ok {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, nil)
			return
		}
		if err := d.root.Rename(of.path, newPath); err != nil {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), nil)
			return
		}
		d.mu.Lock()
		of.path = newPath
		d.mu.Unlock()
		var out [4]byte
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	case FileBasicInformation:
		// Timestamps — acknowledge but don't enforce (os.Chtimes is limited)
		var out [4]byte
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])

	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

func timeToFiletime(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano()/100) + windowsEpochDiff
}

// filetimeToTime converts a Windows FILETIME to time.Time.
func filetimeToTime(ft uint64) time.Time {
	if ft == 0 || ft < windowsEpochDiff {
		return time.Time{}
	}
	nsec := (int64(ft) - windowsEpochDiff) * 100
	return time.Unix(nsec/1e9, nsec%1e9)
}

// fileInfoToAttributes converts os.FileInfo to NT file attributes.
func fileInfoToAttributes(fi fs.FileInfo) uint32 {
	attrs := uint32(0)
	if fi.IsDir() {
		attrs |= FileAttrDirectory
	}
	if fi.Mode()&0200 == 0 {
		attrs |= FileAttrReadOnly
	}
	if isHidden(fi.Name(), fi) {
		attrs |= FileAttrHidden
	}
	if attrs == 0 {
		attrs = FileAttrNormal
	}
	return attrs
}
