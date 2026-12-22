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

// handleQueryDirectory processes IRP_MJ_DIRECTORY_CONTROL with
// IRP_MN_QUERY_DIRECTORY: DR_DRIVE_QUERY_DIRECTORY_REQ's
// FsInformationClass(4), InitialQuery(1), PathLength(4), 23 bytes of
// padding and Path (MS-RDPEFS 2.2.3.3.10). It returns one entry per
// request; the server repeats the request without InitialQuery until it
// gets STATUS_NO_MORE_FILES.
func (d *DiskDevice) handleQueryDirectory(h *Handler, req *IORequest) {
	p := req.Payload
	if len(p) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	infoClass := binary.LittleEndian.Uint32(p[0:4])
	initialQuery := p[4] != 0
	pathLen := binary.LittleEndian.Uint32(p[5:9])
	if int64(pathLen) > int64(len(p)-32) {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory",
		slog.String("infoClass", fmt.Sprintf("0x%X", infoClass)),
		slog.Bool("initial", initialQuery),
		slog.Int("fileID", int(req.FileID)),
		slog.Int("pathLen", int(pathLen)))

	of, ok := d.file(req.FileID)
	if !ok {
		replyZeroed(h, req, StatusNoSuchFile, lengthAndPadding)
		return
	}
	if initialQuery {
		if err := d.startListing(of, decodeUTF16LE(p[32:32+pathLen])); err != nil {
			replyZeroed(h, req, osErrToNTStatus(err), lengthAndPadding)
			return
		}
	}
	name, info, ok := d.nextEntry(of)
	if !ok {
		replyZeroed(h, req, StatusNoMoreFiles, lengthAndPadding)
		return
	}
	out := withLength(buildDirInfo(infoClass, name, info))
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory entry",
		slog.String("name", name), slog.Int("outLen", len(out)))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out)
}

// startListing reads the entries of an open directory and keeps the file name
// part of the search path as the pattern for the requests that follow.
func (d *DiskDevice) startListing(of *openFile, path string) error {
	pattern := path
	if i := strings.LastIndexAny(path, `\/`); i >= 0 {
		pattern = path[i+1:]
	}
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory pattern",
		slog.String("pattern", pattern), slog.String("path", of.path))
	entries, err := fs.ReadDir(d.root.FS(), filepath.ToSlash(of.path))
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	of.dirEntries, of.dirIndex, of.dirPattern, of.dirStarted = entries, 0, pattern, true
	return nil
}

// nextEntry returns the next entry of a directory listing that matches
// its pattern, and false at the end of the listing. Entries that cannot
// be read within the share, such as broken symbolic links, are skipped.
func (d *DiskDevice) nextEntry(of *openFile) (string, fs.FileInfo, bool) {
	for {
		d.mu.Lock()
		idx, pattern := of.dirIndex, of.dirPattern
		if !of.dirStarted || idx >= len(of.dirEntries)+2 {
			d.mu.Unlock()
			return "", nil, false
		}
		of.dirIndex++
		d.mu.Unlock()
		name, path, ok := listingEntry(of, idx, pattern)
		if !ok {
			continue
		}
		if info, err := d.root.Stat(path); err == nil {
			return name, info, true
		}
	}
}

// listingEntry returns the name and share path of entry idx of a
// directory listing, and whether the pattern selects it: "." and ".."
// come first, listed only for a pattern that matches everything.
func listingEntry(of *openFile, idx int, pattern string) (name, path string, ok bool) {
	all := pattern == "" || pattern == "*" || pattern == "*.*"
	switch idx {
	case 0:
		return ".", of.path, all
	case 1:
		return "..", filepath.Dir(of.path), all
	default:
		name := of.dirEntries[idx-2].Name()
		return name, filepath.Join(of.path, name), all || matchPattern(pattern, name)
	}
}

// buildDirInfo builds a directory entry (MS-FSCC 2.4) in
// FileDirectoryInformation (1), FileFullDirectoryInformation (2),
// FileBothDirectoryInformation (3) or FileNamesInformation (12); any other
// class gets the FileDirectoryInformation layout. NextEntryOffset and
// FileIndex are 0: each reply holds one entry.
func buildDirInfo(infoClass uint32, name string, info fs.FileInfo) []byte {
	le := binary.LittleEndian
	nameUTF16 := encodeUTF16LE(name)
	buf := le.AppendUint32(le.AppendUint32(make([]byte, 0, 104+len(nameUTF16)), 0), 0)
	if infoClass == FileNamesInformation {
		return append(le.AppendUint32(buf, length32(nameUTF16)), nameUTF16...)
	}
	ft := timeToFiletime(info.ModTime())
	for range 4 { // CreationTime, LastAccessTime, LastWriteTime, ChangeTime
		buf = le.AppendUint64(buf, ft)
	}
	size := fileSize(info)
	buf = le.AppendUint64(le.AppendUint64(buf, size), allocationSize(size))
	buf = le.AppendUint32(le.AppendUint32(buf, fileInfoToAttributes(info.Name(), info)), length32(nameUTF16))
	switch infoClass {
	case FileFullDirectoryInformation:
		buf = le.AppendUint32(buf, 0) // EaSize
	case FileBothDirectoryInformation:
		// EaSize, ShortNameLength and ShortName; MS-RDPEFS 2.2.3.3.10
		// leaves out the Reserved byte.
		buf = append(le.AppendUint32(buf, 0), make([]byte, 25)...)
	}
	return append(buf, nameUTF16...)
}

// matchPattern reports whether name matches a Windows search pattern,
// without regard to case: * matches any run of characters and ? any one
// character. Every other character matches itself, so a name holding
// brackets is found by its own name.
func matchPattern(pattern, name string) bool {
	p, n := []rune(strings.ToLower(pattern)), []rune(strings.ToLower(name))
	pi, ni := 0, 0
	star, resume := -1, 0 // the last * seen and where its match ends
	for ni < len(n) {
		switch {
		case pi < len(p) && p[pi] == '*':
			star, resume = pi, ni
			pi++
		case pi < len(p) && (p[pi] == '?' || p[pi] == n[ni]):
			pi++
			ni++
		case star >= 0:
			resume++
			pi, ni = star+1, resume
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
