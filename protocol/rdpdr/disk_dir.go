package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
)

// handleQueryDirectory processes IRP_MJ_DIRECTORY_CONTROL / IRP_MN_QUERY_DIRECTORY.
// Returns one entry per call (MS-RDPEFS 2.2.3.4.10). The server sends repeated
// requests with InitialQuery=0 until we return STATUS_NO_MORE_FILES.
func (d *DiskDevice) handleQueryDirectory(h *Handler, req *IORequest) {
	// MS-RDPEFS 2.2.3.3.10: FsInformationClass(4) + InitialQuery(1) + PathLength(4) + Padding(23) + Path(variable)
	if len(req.Payload) < 32 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	infoClass := binary.LittleEndian.Uint32(req.Payload[0:4])
	initialQuery := req.Payload[4] != 0
	pathLen := binary.LittleEndian.Uint32(req.Payload[5:9])
	// padding at [9:32]
	if uint64(pathLen) > uint64(len(req.Payload)-32) {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Bool("initial", initialQuery),
		slog.Int("fileID", int(req.FileID)),
		slog.Int("pathLen", int(pathLen)))

	d.mu.Lock()
	of, ok := d.files[req.FileID]
	d.mu.Unlock()

	if !ok {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}

	if initialQuery {
		var pattern string
		if pathLen > 0 {
			pattern = decodeUTF16LE(req.Payload[32 : 32+pathLen])
			// Extract just the filename part for matching
			if idx := strings.LastIndexAny(pattern, "\\/"); idx >= 0 {
				pattern = pattern[idx+1:]
			}
		}

		d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory pattern",
			slog.String("pattern", pattern),
			slog.Int("fileID", int(req.FileID)))

		entries, err := fs.ReadDir(d.root.FS(), filepath.ToSlash(of.path))
		if err != nil {
			h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), nil)
			return
		}

		d.mu.Lock()
		of.dirEntries = entries
		of.dirIndex = 0
		of.dirPattern = pattern
		of.dirStarted = true
		d.mu.Unlock()
	}

	// Determine whether "." and ".." should be included.
	// Only include them for wildcard patterns that match everything.
	d.mu.Lock()
	pattern := of.dirPattern
	includeMetaDirs := pattern == "" || pattern == "*" || pattern == "*.*"
	totalEntries := len(of.dirEntries) + 2 // +2 for "." and ".."
	for {
		idx := of.dirIndex
		if !of.dirStarted || idx >= totalEntries {
			d.mu.Unlock()
			// Length(4)=0 + Padding(1)=0 per MS-RDPEFS 2.2.3.4.10
			var noMore [5]byte
			h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoMoreFiles, noMore[:])
			return
		}
		of.dirIndex++
		d.mu.Unlock()

		var name string
		var info fs.FileInfo
		var err error

		switch idx {
		case 0: // "."
			if !includeMetaDirs {
				d.mu.Lock()
				continue
			}
			name = "."
			info, err = d.root.Stat(of.path)
		case 1: // ".."
			if !includeMetaDirs {
				d.mu.Lock()
				continue
			}
			name = ".."
			parent := filepath.Dir(of.path)
			info, err = d.root.Stat(parent)
		default:
			entry := of.dirEntries[idx-2]
			name = entry.Name()
			if !includeMetaDirs && !matchPattern(pattern, name) {
				d.mu.Lock()
				continue
			}
			// Resolve entry attributes within the share, including symlink targets.
			info, err = d.root.Stat(filepath.Join(of.path, name))
		}
		if err != nil {
			// Skip this entry (broken symlink, etc.) and try the next one.
			d.mu.Lock()
			continue
		}

		out := buildDirInfo(infoClass, name, info)
		d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory entry",
			slog.String("name", name),
			slog.String("pattern", pattern),
			slog.Int("outLen", len(out)))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out)
		return
	}
}

// buildDirInfo builds a directory information entry with a Length(4) prefix
// for use in DR_DRIVE_QUERY_DIRECTORY_RSP. Supports FileDirectoryInformation (1),
// FileFullDirectoryInformation (2), FileBothDirectoryInformation (3), and
// FileNamesInformation (12).
func buildDirInfo(infoClass uint32, name string, info fs.FileInfo) []byte {
	nameUTF16 := encodeUTF16LE(name)
	ft := timeToFiletime(info.ModTime())
	var fileSize uint64
	if !info.IsDir() {
		fileSize = uint64(info.Size())
	}
	attrs := fileInfoToAttributes(info)
	allocSize := (fileSize + 4095) &^ 4095

	// FileNamesInformation (class 12): NextEntryOffset(4) + FileIndex(4) + FileNameLength(4) + FileName
	if infoClass == FileNamesInformation {
		const fixed = 12
		out := make([]byte, 4+fixed+len(nameUTF16))
		binary.LittleEndian.PutUint32(out[0:4], uint32(fixed+len(nameUTF16)))
		binary.LittleEndian.PutUint32(out[12:16], uint32(len(nameUTF16)))
		copy(out[4+fixed:], nameUTF16)
		return out
	}

	// Common base for classes 1, 2, 3: NextEntryOffset(4) + FileIndex(4) +
	// CreationTime(8) + LastAccessTime(8) + LastWriteTime(8) + ChangeTime(8) +
	// EndOfFile(8) + AllocationSize(8) + FileAttributes(4) + FileNameLength(4) = 64
	const baseFixed = 64
	var fixedLen int
	switch infoClass {
	case FileFullDirectoryInformation:
		fixedLen = baseFixed + 4 // + EaSize(4) = 68
	case FileBothDirectoryInformation:
		fixedLen = baseFixed + 4 + 25 // + EaSize(4) + ShortNameLength(1) + ShortName(24) = 93
	default: // FileDirectoryInformation or unknown — use base
		fixedLen = baseFixed
	}

	out := make([]byte, 4+fixedLen+len(nameUTF16))
	binary.LittleEndian.PutUint32(out[0:4], uint32(fixedLen+len(nameUTF16)))
	// out[4:8] = NextEntryOffset = 0 (single entry)
	// out[8:12] = FileIndex = 0
	binary.LittleEndian.PutUint64(out[12:20], ft)                     // CreationTime
	binary.LittleEndian.PutUint64(out[20:28], ft)                     // LastAccessTime
	binary.LittleEndian.PutUint64(out[28:36], ft)                     // LastWriteTime
	binary.LittleEndian.PutUint64(out[36:44], ft)                     // ChangeTime
	binary.LittleEndian.PutUint64(out[44:52], fileSize)               // EndOfFile
	binary.LittleEndian.PutUint64(out[52:60], allocSize)              // AllocationSize
	binary.LittleEndian.PutUint32(out[60:64], attrs)                  // FileAttributes
	binary.LittleEndian.PutUint32(out[64:68], uint32(len(nameUTF16))) // FileNameLength
	// EaSize, ShortNameLength, ShortName left as zero
	copy(out[4+fixedLen:], nameUTF16)
	return out
}

// matchPattern performs Windows-style case-insensitive filename matching.
// Supports * (match zero or more characters) and ? (match exactly one character).
func matchPattern(pattern, name string) bool {
	// Case-insensitive: compare in lower case
	matched, _ := filepath.Match(strings.ToLower(pattern), strings.ToLower(name))
	return matched
}
