// Printer redirection device (MS-RDPEPC).
// Print jobs are accumulated in memory and written to local files on close.
// Optionally, jobs are submitted to a network printer via IPP (RFC 8010/8011).

package rdpdr

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxPrintJobs caps the print jobs a server can hold open.
const maxPrintJobs = 256

// maxPrintBytes caps the print data held in memory across a printer's
// open jobs, so that a server cannot exhaust the client's memory.
const maxPrintBytes = 512 << 20

// ippTimeout bounds an IPP submission, which runs while the server waits
// for the job's close.
const ippTimeout = 60 * time.Second

// PrinterDevice represents a redirected printer.
type PrinterDevice struct {
	id           uint32
	name         string // Printer name visible on server
	driverName   string // Windows driver name
	outputDir    string // Directory to save print jobs (empty = no file output)
	ippURL       string // IPP printer URL (empty = no IPP submission)
	isDefault    bool   // Announce as default printer
	log          *slog.Logger
	mu           sync.Mutex
	nextID       uint32
	jobs         map[uint32]*printJob
	buffered     int // print data held across open jobs
	ippReqID     atomic.Uint32
	cachedConfig []byte // CachedPrinterConfigData from server (MS-RDPEPC 2.2.2.3)

	// maxBuffered and ippTimeout are maxPrintBytes and ippTimeout,
	// lowered by tests.
	maxBuffered int
	ippTimeout  time.Duration
}

// printJob is an open print job: its data and where to save it.
type printJob struct {
	buf    []byte
	path   string
	failed bool // the job passed maxBuffered and is dropped on close
}

// NewPrinterDevice creates a new printer device.
func NewPrinterDevice(id uint32, name, driverName, outputDir, ippURL string, isDefault bool, log *slog.Logger) *PrinterDevice {
	if driverName == "" {
		driverName = "MS Publisher Imagesetter"
	}
	return &PrinterDevice{
		id:          id,
		name:        name,
		driverName:  driverName,
		outputDir:   outputDir,
		ippURL:      ippURL,
		isDefault:   isDefault,
		log:         log.With("device", name),
		jobs:        make(map[uint32]*printJob),
		maxBuffered: maxPrintBytes,
		ippTimeout:  ippTimeout,
	}
}

// ID returns the device ID.
func (p *PrinterDevice) ID() uint32 { return p.id }

// Type returns DeviceTypePrinter.
func (p *PrinterDevice) Type() uint32 { return DeviceTypePrinter }

// Name returns the printer display name.
func (p *PrinterDevice) Name() string { return p.name }

// DeviceData encodes the printer announce data per MS-RDPEPC 2.2.2.1:
// Flags, CodePage, PnPNameLen, DriverNameLen, PrintNameLen and
// CachedFieldsLen, then the driver name and printer name as
// null-terminated UTF-16LE and the configuration the server cached.
func (p *PrinterDevice) DeviceData() []byte {
	driver := append(encodeUTF16LE(p.driverName), 0, 0)
	name := append(encodeUTF16LE(p.name), 0, 0)
	// MS-RDPEPC 2.2.2.1 Printer Announce Flags (no TSPRINTER, no ASCII)
	var flags uint32
	if p.isDefault {
		flags = 0x00000002 // RDPDR_PRINTER_ANNOUNCE_FLAG_DEFAULTPRINTER
	}
	p.mu.Lock()
	cachedConfig := p.cachedConfig
	p.mu.Unlock()

	le := binary.LittleEndian
	buf := le.AppendUint32(le.AppendUint32(le.AppendUint32(nil, flags), 0), 0) // CodePage, PnPNameLen
	buf = le.AppendUint32(le.AppendUint32(buf, length32(driver)), length32(name))
	buf = le.AppendUint32(buf, length32(cachedConfig))
	return slices.Concat(buf, driver, name, cachedConfig)
}

// HandleIRP dispatches an I/O request to the appropriate handler.
func (p *PrinterDevice) HandleIRP(h *Handler, req *IORequest) {
	switch req.MajorFn {
	case IrpCreate:
		p.handleCreate(h, req)
	case IrpWrite:
		p.handleWrite(h, req)
	case IrpClose:
		p.handleClose(h, req)
	case IrpDeviceControl:
		// No IOCTLs: success with no output.
		replyZeroed(h, req, StatusSuccess, lengthField)
	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}

// handleCreate starts a print job, unless maxPrintJobs are open, and
// returns its file ID.
func (p *PrinterDevice) handleCreate(h *Handler, req *IORequest) {
	p.mu.Lock()
	if len(p.jobs) >= maxPrintJobs {
		p.mu.Unlock()
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "print job limit reached", slog.Int("limit", maxPrintJobs))
		replyZeroed(h, req, StatusTooManyOpenedFiles, lengthAndPadding)
		return
	}
	fileID := p.nextID
	p.nextID++
	var path string
	if p.outputDir != "" {
		ts := time.Now().Format("20060102_150405")
		path = filepath.Join(p.outputDir, fmt.Sprintf("%s_%s_%03d.prn", p.name, ts, fileID))
	}
	p.jobs[fileID] = &printJob{path: path}
	p.mu.Unlock()

	p.log.LogAttrs(context.Background(), slog.LevelInfo, "print job created",
		slog.Int("fileID", int(fileID)), slog.String("path", path))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, fileID), FileCreated))
}

// handleWrite adds data to a print job: at most the request's Length of
// the data that arrived. A write that would take the data held across
// open jobs past maxBuffered fails with STATUS_DISK_FULL, and the job is
// dropped.
func (p *PrinterDevice) handleWrite(h *Handler, req *IORequest) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	// Offset at Payload[4:12], 20 bytes of padding, then the data.
	data := req.Payload[32:]
	if int64(length) < int64(len(data)) {
		data = data[:length]
	}
	status := p.addData(req.FileID, data)
	if status != StatusSuccess {
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, length32(data)), 0))
}

// addData appends data to an open job unless that takes the data held
// across open jobs past maxBuffered; then it drops the job's data and
// marks it failed.
func (p *PrinterDevice) addData(fileID uint32, data []byte) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	job, ok := p.jobs[fileID]
	switch {
	case !ok:
		return StatusInvalidDeviceRequest
	case job.failed:
		return StatusDiskFull
	case p.buffered+len(data) > p.maxBuffered:
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "print job dropped: too much print data held",
			slog.Int("fileID", int(fileID)), slog.Int("limit", p.maxBuffered))
		p.buffered -= len(job.buf)
		job.buf, job.failed = nil, true
		return StatusDiskFull
	default:
		job.buf = append(job.buf, data...)
		p.buffered += len(data)
		return StatusSuccess
	}
}

// handleClose ends a print job: it saves the job's data and submits it
// over IPP, unless the job is empty; a dropped job holds no data.
func (p *PrinterDevice) handleClose(h *Handler, req *IORequest) {
	p.mu.Lock()
	job, ok := p.jobs[req.FileID]
	delete(p.jobs, req.FileID)
	if ok {
		p.buffered -= len(job.buf)
	}
	p.mu.Unlock()

	if ok && len(job.buf) > 0 {
		p.saveJob(job)
		p.submitJob(job)
	}
	replyZeroed(h, req, StatusSuccess, lengthAndPadding)
}

// saveJob writes a job's data to its file, when the printer has an
// output directory.
func (p *PrinterDevice) saveJob(job *printJob) {
	if job.path == "" {
		return
	}
	if err := os.WriteFile(job.path, job.buf, 0o644); err != nil {
		p.log.LogAttrs(context.Background(), slog.LevelError, "print job write failed",
			slog.String("path", job.path), slog.Any("err", err))
		return
	}
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "print job saved",
		slog.String("path", job.path), slog.Int("bytes", len(job.buf)))
}

// submitJob sends a job to the printer's IPP URL, when it has one.
func (p *PrinterDevice) submitJob(job *printJob) {
	if p.ippURL == "" {
		return
	}
	if err := p.submitIPP(job); err != nil {
		p.log.LogAttrs(context.Background(), slog.LevelError, "IPP submit failed",
			slog.String("url", p.ippURL), slog.Any("err", err))
		return
	}
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "IPP job submitted",
		slog.String("url", p.ippURL), slog.Int("bytes", len(job.buf)))
}

// submitIPP sends an IPP Print-Job request (RFC 8010) to the configured
// URL, within the printer's IPP timeout.
func (p *PrinterDevice) submitIPP(job *printJob) error {
	var buf bytes.Buffer
	buf.Grow(256 + len(job.buf))
	// Version 2.0, operation Print-Job (0x0002), request ID, and the
	// operation attributes group tag.
	buf.Write([]byte{0x02, 0x00, 0x00, 0x02})
	buf.Write(binary.BigEndian.AppendUint32(nil, p.ippReqID.Add(1)))
	buf.WriteByte(0x01)
	jobName := fmt.Sprintf("%s_%s", p.name, time.Now().Format("20060102_150405"))
	for _, a := range []struct {
		tag         byte
		name, value string
	}{
		{0x47, "attributes-charset", "utf-8"},
		{0x48, "attributes-natural-language", "en"},
		{0x45, "printer-uri", p.ippURL},
		{0x49, "document-format", "application/octet-stream"},
		{0x42, "job-name", jobName},
	} {
		if err := ippWriteAttr(&buf, a.tag, a.name, a.value); err != nil {
			return err
		}
	}
	buf.WriteByte(0x03) // end of attributes
	buf.Write(job.buf)

	// net/http speaks http://, which ipp:// stands for.
	httpURL := p.ippURL
	if strings.HasPrefix(httpURL, "ipp://") {
		httpURL = "http://" + httpURL[6:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.ippTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpURL, &buf)
	if err != nil {
		return fmt.Errorf("ipp: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/ipp")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("ipp: post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }() // the response has been read or abandoned
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ipp: server returned %s", resp.Status)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("ipp: read response: %w", err)
	}
	return nil
}

// ippWriteAttr writes a single IPP attribute: tag(1), nameLen(2), name,
// valueLen(2) and value. A name or value too long for its 16-bit length
// is an error.
func ippWriteAttr(buf *bytes.Buffer, tag byte, name, value string) error {
	nameLen, valueLen := uint64(len(name)), uint64(len(value))
	if nameLen > math.MaxUint16 || valueLen > math.MaxUint16 {
		return fmt.Errorf("ipp: attribute %.40q of %d bytes is too long", name, valueLen)
	}
	buf.WriteByte(tag)
	buf.Write(binary.BigEndian.AppendUint16(nil, uint16(nameLen)))
	buf.WriteString(name)
	buf.Write(binary.BigEndian.AppendUint16(nil, uint16(valueLen)))
	buf.WriteString(value)
	return nil
}
