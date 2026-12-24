package rdpdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// maxListingBytes bounds the name bytes and string slots retained across
// all outstanding directory searches on one drive.
const maxListingBytes = 8 << 20

// errListingLimit refuses a search before returning a partial listing.
var errListingLimit = errors.New("directory search exceeds drive budget")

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
	if initialQuery && int64(pathLen) > int64(len(p)-32) {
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
		if err := d.startListing(of, decodeUTF16LE(p[32:][:pathLen])); err != nil {
			replyZeroed(h, req, osErrToNTStatus(err), lengthAndPadding)
			return
		}
	}
	name, info, ok := d.nextEntry(of)
	if !ok {
		status := StatusNoMoreFiles
		if initialQuery {
			status = StatusNoSuchFile
		}
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	out := withLength(buildDirInfo(infoClass, name, info))
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory entry",
		slog.String("name", name), slog.Int("outLen", len(out)))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out)
}

// startListing replaces any earlier search, even if the new one fails.
// Only a complete snapshot can be continued by later requests.
func (d *DiskDevice) startListing(of *openFile, path string) error {
	d.endListing(of)
	pattern := path
	if i := strings.LastIndexAny(path, `\/`); i >= 0 {
		pattern = path[i+1:]
	}
	d.log.LogAttrs(context.Background(), slog.LevelDebug, "QueryDirectory pattern",
		slog.String("pattern", pattern), slog.String("path", of.path))
	dir, err := d.root.Open(of.path)
	if err != nil {
		return err
	}
	entries, size, err := readListing(dir, pattern, d.listingRoom)
	if errClose := dir.Close(); err == nil {
		err = errClose
	}
	if err != nil {
		return err
	}
	of.dirEntries, of.dirBytes = entries, size
	d.listingRoom -= size
	return nil
}

// readListing keeps only matching names, sorted as before. Read in
// batches so a large directory cannot allocate a full listing before
// the budget check. Charge 16 bytes per string slot, including unused
// capacity, enough for a pointer and a length on 64-bit systems.
func readListing(dir *os.File, pattern string, budget int) ([]string, int, error) {
	all := pattern == "" || pattern == "*" || pattern == "*.*"
	var names []string
	var nameBytes int
	if all {
		names = []string{".", ".."}
		nameBytes = 3
	}
	first := len(names)
	p := []rune(strings.ToLower(pattern))
	for {
		batch, err := dir.Readdirnames(128)
		for _, name := range batch {
			if all || matchPattern(p, name) {
				names = append(names, name)
				nameBytes += len(name)
			}
		}
		size := nameBytes + 16*cap(names)
		if size > budget {
			return nil, 0, errListingLimit
		}
		if errors.Is(err, io.EOF) {
			slices.Sort(names[first:])
			return names, size, nil
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

// endListing returns a snapshot's space on exhaustion, restart or close.
func (d *DiskDevice) endListing(of *openFile) {
	d.listingRoom += of.dirBytes
	of.dirEntries, of.dirBytes = nil, 0
}

// nextEntry skips entries that can no longer be read within the share.
// Release the snapshot with the last result, even if the server never
// asks for another entry.
func (d *DiskDevice) nextEntry(of *openFile) (string, fs.FileInfo, bool) {
	for len(of.dirEntries) > 0 {
		name := of.dirEntries[0]
		of.dirEntries[0] = ""
		of.dirEntries = of.dirEntries[1:]
		if len(of.dirEntries) == 0 {
			d.endListing(of)
		}
		path := filepath.Join(of.path, name)
		if name == ".." {
			path = filepath.Dir(of.path)
		}
		if info, err := d.root.Stat(path); err == nil {
			return name, info, true
		}
	}
	return "", nil, false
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

// matchPattern reports whether name matches a lowercased search pattern,
// without regard to case: * matches any run of characters and ? any one
// character. Every other character matches itself, so a name holding
// brackets is found by its own name.
func matchPattern(p []rune, name string) bool {
	n := []rune(strings.ToLower(name))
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
