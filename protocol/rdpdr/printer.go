// Printer redirection device (MS-RDPEPC).
// Print jobs are accumulated in memory and written to local files on close.
// Optionally, jobs are submitted to a network printer via IPP (RFC 8010/8011).

package rdpdr

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// maxPrintJobs caps the print jobs a printer holds: open, waiting for
// delivery or being delivered.
const maxPrintJobs = 256

// maxPrintBytes caps the print data held in memory across those jobs, so
// that a server cannot exhaust the client's memory.
const maxPrintBytes = 512 << 20

// maxNameTries caps the names tried for a saved print job.
const maxNameTries = 1000

// ippPort is the port that ipp and ipps URLs stand for.
const ippPort = "631"

// ippTimeout bounds an IPP submission, which holds up the printer's later
// jobs and the reply to the job's close.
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
	jobs         map[uint32]*printJob // open jobs
	queue        []closedJob          // jobs waiting for delivery, oldest first
	delivering   bool                 // a goroutine is running the queue
	held         int                  // jobs open, waiting or being delivered
	buffered     int                  // print data of the held jobs
	ippReqID     atomic.Uint32
	cachedConfig []byte // CachedPrinterConfigData from server (MS-RDPEPC 2.2.2.3)

	// maxBuffered and ippTimeout are maxPrintBytes and ippTimeout,
	// lowered by tests.
	maxBuffered int
	ippTimeout  time.Duration

	// session ends when the device closes: it stops an IPP submission and
	// keeps later completions from the server.
	session    context.Context
	endSession context.CancelFunc
}

// printJob is an open print job: its data and where to save it.
type printJob struct {
	buf     []byte
	path    string
	failure uint32 // why the job was dropped, or StatusSuccess
}

// closedJob is a job that waits for delivery and the close to answer then.
type closedJob struct {
	job *printJob
	h   *Handler
	req *IORequest
}

// NewPrinterDevice creates a new printer device.
func NewPrinterDevice(id uint32, name, driverName, outputDir, ippURL string, isDefault bool, log *slog.Logger) *PrinterDevice {
	if driverName == "" {
		driverName = "MS Publisher Imagesetter"
	}
	session, endSession := context.WithCancel(context.Background())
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
		session:     session,
		endSession:  endSession,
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

// handleCreate starts a print job, unless maxPrintJobs are open or not yet
// delivered, and returns its file ID.
func (p *PrinterDevice) handleCreate(h *Handler, req *IORequest) {
	p.mu.Lock()
	if p.held >= maxPrintJobs {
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
	p.held++
	p.mu.Unlock()

	p.log.LogAttrs(context.Background(), slog.LevelInfo, "print job created",
		slog.Int("fileID", int(fileID)), slog.String("path", path))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, fileID), FileCreated))
}

// handleWrite adds data to a print job: the request's Length of the data
// that arrived. A write with less data than that fails with
// STATUS_INVALID_PARAMETER, and one that would take the data of all held jobs
// past maxBuffered with STATUS_DISK_FULL. Either leaves a gap in the
// document, so the job is dropped.
func (p *PrinterDevice) handleWrite(h *Handler, req *IORequest) {
	data, ok := printData(req.Payload)
	var status uint32
	if ok {
		status = p.addData(req.FileID, data)
	} else {
		status = p.dropIncomplete(req.FileID)
	}
	if status != StatusSuccess {
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, length32(data)), 0))
}

// printData returns the data of a DR_WRITE_REQ: Length, Offset, which a
// printer ignores, 20 bytes of padding and the data. It returns false when
// less than Length arrived.
func printData(payload []byte) ([]byte, bool) {
	if len(payload) < 32 {
		return nil, false
	}
	length, data := binary.LittleEndian.Uint32(payload[0:4]), payload[32:]
	if int64(length) > int64(len(data)) {
		return nil, false
	}
	return data[:length], true
}

// addData appends data to an open job unless that takes the data of all
// held jobs past maxBuffered; then it drops the job.
func (p *PrinterDevice) addData(fileID uint32, data []byte) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	job, ok := p.jobs[fileID]
	switch {
	case !ok:
		return StatusInvalidDeviceRequest
	case job.failure != StatusSuccess:
		return job.failure
	case p.buffered+len(data) > p.maxBuffered:
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "print job dropped: too much print data held",
			slog.Int("fileID", int(fileID)), slog.Int("limit", p.maxBuffered))
		p.drop(job, StatusDiskFull)
		return StatusDiskFull
	default:
		job.buf = append(job.buf, data...)
		p.buffered += len(data)
		return StatusSuccess
	}
}

// dropIncomplete drops the open job, if there is one, that a write with
// missing data was for, and returns the status for the write.
func (p *PrinterDevice) dropIncomplete(fileID uint32) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if job, ok := p.jobs[fileID]; ok && job.failure == StatusSuccess {
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "print job dropped: a write is missing data",
			slog.Int("fileID", int(fileID)))
		p.drop(job, StatusInvalidParameter)
	}
	return StatusInvalidParameter
}

// drop releases a job's data; its later writes and its close fail with
// status. The caller must hold p.mu.
func (p *PrinterDevice) drop(job *printJob, status uint32) {
	p.buffered -= len(job.buf)
	job.buf, job.failure = nil, status
}

// handleClose ends a print job and queues its data for delivery: a disk or
// printer can be slow, and the session's reader must not wait for it. It
// answers the close itself for an empty job, and for a dropped one, whose
// close fails.
func (p *PrinterDevice) handleClose(h *Handler, req *IORequest) {
	p.mu.Lock()
	job, ok := p.jobs[req.FileID]
	delete(p.jobs, req.FileID)
	if ok && len(job.buf) > 0 {
		// The request's payload belongs to the reader; the reply needs
		// only the IDs.
		p.queue = append(p.queue, closedJob{job, h, &IORequest{DeviceID: req.DeviceID, CompletionID: req.CompletionID}})
		if !p.delivering {
			p.delivering = true
			go p.runQueue()
		}
		p.mu.Unlock()
		return
	}
	if ok {
		p.held--
	}
	p.mu.Unlock()

	status := StatusSuccess
	if ok {
		status = job.failure
	}
	replyZeroed(h, req, status, lengthAndPadding)
}

// runQueue delivers the queued jobs in order and answers each one's close,
// until the queue is empty. Once the device is closed it only delivers: a
// late reply could reach the next connection.
func (p *PrinterDevice) runQueue() {
	for {
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.delivering = false
			p.mu.Unlock()
			return
		}
		c := p.queue[0]
		p.queue[0] = closedJob{} // drop the queue's hold on the data
		p.queue = p.queue[1:]
		p.mu.Unlock()

		status := p.deliver(c.job)
		p.mu.Lock()
		p.held--
		p.buffered -= len(c.job.buf)
		p.mu.Unlock()
		if p.session.Err() == nil {
			replyZeroed(c.h, c.req, status, lengthAndPadding)
		}
	}
}

// Close drops the unfinished jobs and stops an IPP submission in progress.
// It does not wait: finished jobs are still saved to the output directory,
// but no longer submitted over IPP, and nothing more is sent to the server.
func (p *PrinterDevice) Close() {
	p.endSession()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held -= len(p.jobs)
	for _, job := range p.jobs {
		p.buffered -= len(job.buf)
	}
	clear(p.jobs)
}

// deliver saves a job and submits it over IPP, as far as the printer has
// these destinations, and returns the status for the server. One delivery is
// enough for success, since a server that retried a job after a failure
// would print or save it twice; the log names the destination that failed.
func (p *PrinterDevice) deliver(job *printJob) uint32 {
	saved, submitted := p.saveJob(job), p.submitJob(job)
	if saved || submitted {
		return StatusSuccess
	}
	return StatusUnsuccessful
}

// saveJob writes a job's data to a new file, when the printer has an
// output directory, and reports whether it did.
func (p *PrinterDevice) saveJob(job *printJob) bool {
	if job.path == "" {
		return false
	}
	path, err := writeNewFile(job.path, job.buf)
	if err != nil {
		p.log.LogAttrs(context.Background(), slog.LevelError, "print job write failed",
			slog.String("path", job.path), slog.Any("err", err))
		return false
	}
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "print job saved",
		slog.String("path", path), slog.Int("bytes", len(job.buf)))
	return true
}

// writeNewFile writes data to a file it creates at path or, when that name
// is taken, at the first free one with _2, _3 and so on before the
// extension, and returns the path it used. It never replaces a file, and
// removes its own if it cannot write all the data.
func writeNewFile(path string, data []byte) (string, error) {
	f, err := createNewFile(path)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}

// createNewFile creates the file for [writeNewFile].
func createNewFile(path string) (*os.File, error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }() // only names the directory
	name := filepath.Base(path)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for n := 2; ; n++ {
		f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil || !errors.Is(err, fs.ErrExist) || n > maxNameTries {
			return f, err
		}
		name = fmt.Sprintf("%s_%d%s", base, n, ext)
	}
}

// submitJob sends a job to the printer's IPP URL, when it has one, and
// reports whether the printer confirmed it.
func (p *PrinterDevice) submitJob(job *printJob) bool {
	if p.ippURL == "" {
		return false
	}
	if err := p.submitIPP(job); err != nil {
		p.log.LogAttrs(context.Background(), slog.LevelError, "IPP submit failed",
			slog.String("url", p.ippURL), slog.Any("err", err))
		return false
	}
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "IPP job submitted",
		slog.String("url", p.ippURL), slog.Int("bytes", len(job.buf)))
	return true
}

// submitIPP sends an IPP Print-Job request (RFC 8010) to the configured URL,
// within the printer's IPP timeout and until the device closes, and returns
// an error unless the reply confirms the job. It never repeats a request:
// after a lost or unusable reply the printer may have the job.
func (p *PrinterDevice) submitIPP(job *printJob) error {
	var buf bytes.Buffer
	// Version 2.0, operation Print-Job (0x0002), request ID, and the
	// operation attributes group tag.
	buf.Write([]byte{0x02, 0x00, 0x00, 0x02})
	requestID := p.ippReqID.Add(1)
	buf.Write(binary.BigEndian.AppendUint32(nil, requestID))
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
	buf.WriteByte(0x03) // end of attributes, before the document
	// Send the document from the job's own buffer: a copy would double the
	// memory that maxBuffered counts.
	body := func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(bytes.NewReader(buf.Bytes()), bytes.NewReader(job.buf)))
	}

	endpoint, err := ippEndpoint(p.ippURL)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(p.session, p.ippTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body())
	if err != nil {
		return fmt.Errorf("ipp: create request: %w", err)
	}
	req.ContentLength = int64(buf.Len()) + int64(len(job.buf))
	req.GetBody = func() (io.ReadCloser, error) { return body(), nil } // for a redirect
	req.Header.Set("Content-Type", "application/ipp")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("ipp: post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }() // the response has been read or abandoned
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ipp: server returned %s", resp.Status)
	}
	return checkIPPResponse(resp, requestID)
}

// ippEndpoint returns the HTTP address behind a printer's URL: http for ipp
// and https for ipps, on port 631 unless the URL names one (RFC 8010 5 and
// RFC 7472). An http or https URL is its own address.
func ippEndpoint(printer string) (string, error) {
	u, err := url.Parse(printer)
	if err != nil {
		return "", fmt.Errorf("ipp: printer address: %w", err)
	}
	if u.Hostname() == "" {
		return "", errors.New("ipp: printer address names no host")
	}
	switch u.Scheme {
	case "http", "https":
		return printer, nil
	case "ipp":
		u.Scheme = "http"
	case "ipps":
		u.Scheme = "https"
	default:
		return "", fmt.Errorf("ipp: printer address starts with %q, want ipp, ipps, http or https", u.Scheme)
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), ippPort)
	}
	return u.String(), nil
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
