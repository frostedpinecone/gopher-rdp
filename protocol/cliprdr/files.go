package cliprdr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits for the outgoing clipboard. At most one read runs per offer.
// Allow a replacement while a previous file system read is still unwinding.
const (
	MaxClipboardFiles = 32
	maxFileWorkers    = 2
	maxFileRequests   = 8
	maxFileChunk      = 4 << 20
)

// Registered format IDs are private to the sender. The peer recognizes
// FileGroupDescriptorW by name and requests it using our ID.
const (
	fileListFormat     = 0xC001
	fileDescriptorSize = 592
	fileContentsSize   = 1
	fileContentsRange  = 2
)

// FileOffer records the local selection shown for approval. Preparing
// one neither opens files nor sends names. A new copy invalidates it.
type FileOffer struct {
	h     *Handler
	epoch uint64
	files []selectedFile
}

// selectedFile identifies a file at selection time, before approval.
type selectedFile struct {
	path string
	info os.FileInfo
	size uint64
}

// fileReader supplies random access to a single approved local file.
type fileReader interface {
	io.ReaderAt
	io.Closer
	Stat() (os.FileInfo, error)
}

// fileTransfer owns the open handles for one approved clipboard. Its
// worker closes them when the clipboard is retired, even during a read.
type fileTransfer struct {
	seq                 uint64
	offer               *FileOffer
	open                []fileReader
	ready, stop         chan struct{}
	requests            chan fileRequest
	accepted, described bool // under Handler.mu
}

// fileRequest is a validated MS-RDPECLIP 2.2.5.3 request.
type fileRequest struct {
	stream, index, kind, count uint32
	offset                     uint64
}

// EnableFileStreaming opts in to sending files. Call before Monitor Ready.
// The peer still needs a separately approved [FileOffer] for every copy.
func (h *Handler) EnableFileStreaming() {
	h.mu.Lock()
	h.allowFiles = true
	h.mu.Unlock()
}

// negotiateFiles requires long format names for FileGroupDescriptorW.
// An offer lives only until the next copy, so we never negotiate locking.
func (h *Handler) negotiateFiles(caps uint32) uint32 {
	const required = CBUseLongFormatNames | CBStreamFileclipEnabled
	if !h.allowFiles || caps&required != required {
		return 0
	}
	return CBStreamFileclipEnabled | CBFileclipNoFilePaths | caps&CBHugeFileSupportEnabled
}

// retireFilesLocked invalidates both previews and active offers. No file
// system operation runs under the clipboard lock or on the receive loop.
func (h *Handler) retireFilesLocked() {
	h.fileEpoch++
	if h.files != nil {
		close(h.files.stop)
		h.files = nil
	}
}

// PrepareFiles checks local paths and captures their identities. Only
// use paths explicitly selected by the user. Reject the entire selection
// if even one item cannot be offered as a regular file.
func (h *Handler) PrepareFiles(paths []string) (*FileOffer, error) {
	h.mu.Lock()
	enabled := h.allowFiles && h.enabled && h.ready && !h.closed
	caps, epoch := h.fileCaps, h.fileEpoch
	h.mu.Unlock()
	if !enabled {
		return nil, errors.New("clipboard sharing is off or not ready")
	}
	if caps == 0 {
		return nil, errors.New("the remote computer does not support clipboard file transfers")
	}
	if len(paths) == 0 || len(paths) > MaxClipboardFiles {
		return nil, fmt.Errorf("select between 1 and %d files", MaxClipboardFiles)
	}
	o := &FileOffer{h: h, epoch: epoch}
	seen := make(map[string]bool)
	for _, name := range paths {
		base := filepath.Base(name)
		if !filepath.IsAbs(name) || !validFileName(base) {
			return nil, errors.New("a file name is not supported on the remote desktop")
		}
		key := strings.ToUpper(base)
		if seen[key] {
			return nil, errors.New("choose files with distinct names")
		}
		seen[key] = true
		file, err := inspectFile(name, caps)
		if err != nil {
			return nil, err
		}
		o.files = append(o.files, file)
	}
	return o, nil
}

// inspectFile takes a snapshot of the properties needed for the offer.
func inspectFile(name string, caps uint32) (selectedFile, error) {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return selectedFile{}, errors.New("select regular files only, without folders or links")
	}
	size := info.Size()
	if size < 0 || size > math.MaxUint32 && caps&CBHugeFileSupportEnabled == 0 {
		return selectedFile{}, errors.New("the file size is not supported by this server")
	}
	return selectedFile{name, info, uint64(size)}, nil
}

// validFileName excludes path syntax, device names, ambiguous Windows
// names and control characters that could disguise the approval prompt.
func validFileName(name string) bool {
	if !utf8.ValidString(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, "<>:\"/\\|?*") ||
		strings.TrimRight(name, ". ") != name || len(encodeUTF16LE(name)) >= 520 {
		return false
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimSpace(stem))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		return len(stem) != 4 || stem[3] < '1' || stem[3] > '9'
	}
	return true
}

// Names returns just the base names the remote session would see.
func (o *FileOffer) Names() []string {
	names := make([]string, len(o.files))
	for i, file := range o.files {
		names[i] = filepath.Base(file.path)
	}
	return names
}

// HasFileOffer reports whether the peer accepted this exact selection
// and it still owns the clipboard on this connection.
func (h *Handler) HasFileOffer(o *FileOffer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.files != nil && h.files.offer == o && h.files.accepted
}

// Share opens the approved files and waits for acknowledgement of this
// particular format list. Cancellation before acknowledgement withdraws
// the offer. After success, a new copy, disable or disconnect retires it.
func (o *FileOffer) Share(ctx context.Context) error {
	h := o.h
	if h == nil {
		return errors.New("no files selected")
	}
	if err := h.WaitFormatList(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	current := o.epoch == h.fileEpoch
	h.mu.Unlock()
	if !current {
		return errors.New("clipboard changed, drop the files again")
	}
	f := &fileTransfer{offer: o, ready: make(chan struct{}), stop: make(chan struct{}),
		requests: make(chan fileRequest, maxFileRequests)}
	for _, file := range o.files {
		if err := ctx.Err(); err != nil {
			f.closeFiles()
			return err
		}
		handle, err := file.open()
		if err != nil {
			f.closeFiles()
			return err
		}
		f.open = append(f.open, handle)
	}
	if err := h.offerFiles(ctx, f); err != nil {
		return err
	}
	select {
	case <-f.ready:
	case <-f.stop:
	case <-ctx.Done():
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.files != f {
		return errors.New("the file offer was declined or replaced")
	}
	if err := ctx.Err(); err != nil {
		h.retireFilesLocked()
		return err
	}
	return nil
}

// open verifies the approved identity again after opening and pins that
// handle. No file request ever opens a path supplied by the peer.
func (file selectedFile) open() (*os.File, error) {
	changed := errors.New("a selected file changed or could not be opened")
	info, err := os.Lstat(file.path)
	if err != nil || !os.SameFile(info, file.info) {
		return nil, changed
	}
	handle, err := os.OpenFile(file.path, os.O_RDONLY|fileOpenFlags, 0)
	if err != nil {
		return nil, changed
	}
	if !file.matches(handle) {
		_ = handle.Close()
		return nil, changed
	}
	return handle, nil
}

// matches checks that the original file and its size and timestamp are
// still those that the user approved.
func (file selectedFile) matches(handle fileReader) bool {
	info, err := handle.Stat()
	return err == nil && info.Mode().IsRegular() && os.SameFile(info, file.info) &&
		info.Size() == file.info.Size() && info.ModTime().Equal(file.info.ModTime())
}

// closeFiles releases every file opened for this offer.
func (f *fileTransfer) closeFiles() {
	for _, handle := range f.open {
		_ = handle.Close()
	}
}

// offerFiles binds the transfer to the next format list under listMu.
// Any earlier list must have been answered before it can take ownership.
func (h *Handler) offerFiles(ctx context.Context, f *fileTransfer) error {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	h.mu.Lock()
	if h.closed || !h.enabled || f.offer.epoch != h.fileEpoch || h.listSeq != h.listAckedSeq ||
		h.fileWorkers >= maxFileWorkers || ctx.Err() != nil {
		h.mu.Unlock()
		f.closeFiles()
		return errors.New("clipboard changed or busy, drop the files again")
	}
	h.retireFilesLocked()
	h.localText, h.localImage = "", nil
	h.queued = nil
	h.discardPending = h.pendingFormat != 0
	f.seq = h.listSeq + 1
	h.files = f
	h.fileWorkers++
	h.mu.Unlock()
	go h.serveFiles(f)
	list := encodeFormatListLong([]FormatListEntry{{FormatID: fileListFormat, FormatName: "FileGroupDescriptorW"}})
	if err := h.sendFormatList(list); err != nil {
		h.mu.Lock()
		if h.files == f {
			h.retireFilesLocked()
		}
		h.mu.Unlock()
		return err
	}
	return nil
}

// descriptors builds the packed File List (MS-RDPECLIP 2.2.5.2.3).
func (o *FileOffer) descriptors() []byte {
	le := binary.LittleEndian
	data := make([]byte, 4+len(o.files)*fileDescriptorSize)
	le.PutUint32(data, uint32(min(len(o.files), MaxClipboardFiles)))
	for i, file := range o.files {
		d := data[4+i*fileDescriptorSize:]
		le.PutUint32(d, 0x4044)    // FD_SHOWPROGRESSUI | FD_FILESIZE | FD_ATTRIBUTES
		le.PutUint32(d[36:], 0x80) // FILE_ATTRIBUTE_NORMAL
		le.PutUint32(d[64:], uint32(file.size>>32))
		le.PutUint32(d[68:], uint32(file.size&math.MaxUint32))
		copy(d[72:592], encodeUTF16LE(filepath.Base(file.path)))
	}
	return data
}

// sendFileList allows content requests only after the peer has obtained
// the current list of file indices.
func (h *Handler) sendFileList(valid bool) {
	h.mu.Lock()
	f := h.files
	ok := valid && f != nil && f.accepted
	h.mu.Unlock()
	var data []byte
	if ok {
		data = f.offer.descriptors()
	}
	if err := h.sendFn(encodeFormatDataResponse(ok, data)); err != nil {
		h.log.Error("sending clipboard file list failed", "error", err)
		return
	}
	if ok {
		h.mu.Lock()
		f.described = true
		h.mu.Unlock()
	}
}

// parseFileRequest accepts the 24-byte form and an unused zero lock ID.
// Clipboard locks are never negotiated.
func parseFileRequest(b []byte) (fileRequest, bool) {
	le := binary.LittleEndian
	r := fileRequest{stream: le.Uint32(b)}
	if len(b) != 24 && (len(b) != 28 || le.Uint32(b[24:]) != 0) {
		return r, false
	}
	r.index = le.Uint32(b[4:])
	r.kind = le.Uint32(b[8:])
	r.offset = le.Uint64(b[12:])
	r.count = le.Uint32(b[20:])
	switch r.kind {
	case fileContentsSize:
		return r, r.offset == 0 && r.count == 8
	case fileContentsRange:
		return r, r.count <= maxFileChunk
	}
	return r, false
}

// handleFileRequest never waits for a slot, disk I/O or a previous read.
func (h *Handler) handleFileRequest(b []byte, valid bool) {
	if len(b) < 4 {
		return
	}
	r, ok := parseFileRequest(b)
	h.mu.Lock()
	f := h.files
	if valid && ok && f != nil && f.described && uint64(r.index) < uint64(len(f.open)) {
		select {
		case f.requests <- r:
			h.mu.Unlock()
			return
		default:
		}
	}
	h.mu.Unlock()
	h.sendFileResponse(r.stream, nil)
}

// serveFiles processes one bounded read at a time for this selection.
func (h *Handler) serveFiles(f *fileTransfer) {
	defer func() {
		f.closeFiles()
		h.mu.Lock()
		h.fileWorkers--
		h.mu.Unlock()
	}()
	for {
		select {
		case <-f.stop:
			return
		case r := <-f.requests:
			select {
			case <-f.stop:
				return
			default:
			}
			data := f.read(r)
			h.mu.Lock()
			current := h.files == f
			h.mu.Unlock()
			if !current {
				return
			}
			h.sendFileResponse(r.stream, data)
		}
	}
}

// read fills the response in place, reserving room for the header and
// stream ID. A nil response means failure, distinct from a read at EOF.
func (f *fileTransfer) read(r fileRequest) []byte {
	file, handle := f.offer.files[r.index], f.open[r.index]
	size := file.size
	if r.offset > math.MaxInt64 || r.offset > size || !file.matches(handle) {
		return nil
	}
	if r.kind == fileContentsSize {
		return binary.LittleEndian.AppendUint64(make([]byte, 12, 20), size)
	}
	data := make([]byte, 12+min(uint64(r.count), size-r.offset))
	if _, err := handle.ReadAt(data[12:], int64(r.offset)); err != nil || !file.matches(handle) {
		return nil
	}
	return data
}

// sendFileResponse echoes the stream ID even for a failed request.
func (h *Handler) sendFileResponse(stream uint32, data []byte) {
	flags := CBResponseOK
	if len(data) < 12 || len(data) > maxFileChunk+12 {
		flags = CBResponseFail
		data = make([]byte, 12)
	}
	le := binary.LittleEndian
	le.PutUint16(data, CBFileContentsResponse)
	le.PutUint16(data[2:], flags)
	le.PutUint32(data[4:], uint32(min(len(data), maxFileChunk+12))-8)
	le.PutUint32(data[8:], stream)
	if err := h.sendFn(data); err != nil {
		h.log.Error("sending clipboard file contents failed", "error", err)
	}
}
