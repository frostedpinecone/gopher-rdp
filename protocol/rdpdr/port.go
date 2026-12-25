// Serial and parallel port redirection (MS-RDPESP) shares how a port is opened,
// read, written and closed; the platform files supply the system calls.

package rdpdr

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Limits on the writes waiting for a port, past the one it is writing.
// A write that finds no other waiting is queued whatever its size.
const (
	// maxQueuedWrites is how many writes can wait.
	maxQueuedWrites = 64
	// maxQueuedBytes is how much data the waiting writes can hold.
	maxQueuedBytes = 1 << 20
)

// maxPortReads counts the active read and those waiting behind it.
// Together they can ask for at most one maximum-size read.
const maxPortReads = 64

// port is a redirected serial or parallel port: its handle and the
// requests both kinds of port answer alike.
type port struct {
	id   uint32
	name string // e.g. "COM3" or "LPT1"
	path string // e.g. "/dev/ttyUSB0" or "COM3"
	log  *slog.Logger
	life sync.Mutex // serializes open and close, including the wait for reads
	mu   sync.Mutex
	fd   uintptr  // platform handle, invalidPortHandle when closed
	file *os.File // owns fd when set, so that reads and writes can wait with deadlines

	// The write queue, which one goroutine at a time runs in order.
	writeCancels uint64        // how often the port closed or its writes were aborted, which retires the writes queued before
	writes       []queuedWrite // writes waiting for the port, oldest first
	queued       int           // bytes the waiting writes hold
	writing      bool          // a goroutine is running the queue

	reads      []queuedRead  // oldest first, including the active read
	readBytes  int           // total requested by reads
	readDone   chan struct{} // closed when the read worker exits, nil when idle
	dropReads  bool          // shutdown has no server to answer
	readAborts uint64        // incremented by receive abort and close
	unread     []byte        // serial input saved by a receive abort
	stopRetry  chan struct{} // interrupts waits on a non-pollable parallel port
}

// portHandle is an open port's handle as a request found it.
type portHandle struct {
	fd   uintptr
	file *os.File // owns fd when set

	stopRetry    <-chan struct{}
	readAborts   uint64 // the port's readAborts then
	writeCancels uint64 // the port's writeCancels then
}

// read reads from the port, through its file when it has one.
func (ph portHandle) read(buf []byte) (int, error) {
	if ph.file != nil {
		return ph.transfer(buf, ph.file.Read)
	}
	return portRead(ph.fd, buf)
}

// write writes to the port, through its file when it has one.
func (ph portHandle) write(data []byte) (int, error) {
	if ph.file != nil {
		return ph.transfer(data, ph.file.Write)
	}
	return portWrite(ph.fd, data)
}

// transfer waits between attempts on a non-blocking parallel port that
// Go cannot poll. Leave partial transfers to the caller. Closing the
// port interrupts the wait even if the device never becomes ready.
func (ph portHandle) transfer(buf []byte, attempt func([]byte) (int, error)) (int, error) {
	if ph.stopRetry == nil {
		return attempt(buf)
	}
	for {
		// Close may already have won, even when the timer was ready.
		select {
		case <-ph.stopRetry:
			return 0, os.ErrClosed
		default:
		}
		n, err := attempt(buf)
		if !errors.Is(err, syscall.EAGAIN) {
			return n, err
		}
		if n > 0 {
			return n, nil
		}
		select {
		case <-ph.stopRetry:
			return 0, os.ErrClosed
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// queuedWrite is a write waiting in a port's queue.
type queuedWrite struct {
	h            *Handler
	deviceID     uint32
	completion   uint32
	writeCancels uint64                                 // the port's writeCancels when it was queued
	data         []byte                                 // the queue's own copy
	write        func(portHandle, []byte) (int, uint32) // writes data and returns the count and status
	immediate    bool                                   // an IMMEDIATE_CHAR, answered as an IOCTL
}

// answer completes the write: a DR_WRITE_RSP with the count written and
// its padding, or for an IOCTL the status alone.
func (w *queuedWrite) answer(written int, status uint32) {
	req := &IORequest{DeviceID: w.deviceID, CompletionID: w.completion}
	switch {
	case w.immediate:
		replyZeroed(w.h, req, status, lengthField)
	case status != StatusSuccess && status != StatusTimeout && status != StatusCancelled:
		replyZeroed(w.h, req, status, lengthAndPadding)
	default:
		w.h.sendIOCompletion(w.deviceID, w.completion, status,
			append(binary.LittleEndian.AppendUint32(nil, length32(w.data[:written])), 0))
	}
}

// newPort returns a closed port.
func newPort(id uint32, name, path string, log *slog.Logger) port {
	return port{id: id, name: name, path: path, log: log.With("device", name), fd: invalidPortHandle}
}

// ID returns the device ID.
func (p *port) ID() uint32 { return p.id }

// Name returns the device display name.
func (p *port) Name() string { return p.name }

// handle returns the open port's handle, and false when it is closed.
func (p *port) handle() (portHandle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current(), p.fd != invalidPortHandle
}

// current returns the port's handle as it is now. Caller holds p.mu.
func (p *port) current() portHandle {
	return portHandle{fd: p.fd, file: p.file, stopRetry: p.stopRetry, readAborts: p.readAborts, writeCancels: p.writeCancels}
}

// create answers IRP_MJ_CREATE: it opens the port with open unless it is
// open already, and returns the device ID as the file ID.
func (p *port) create(h *Handler, req *IORequest, open func() (uintptr, error)) {
	p.life.Lock()
	defer p.life.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fd == invalidPortHandle {
		fd, err := open()
		if err != nil {
			p.log.LogAttrs(context.Background(), slog.LevelError, "port open failed",
				slog.String("path", p.path), slog.Any("err", err))
			replyZeroed(h, req, StatusUnsuccessful, lengthAndPadding)
			return
		}
		p.fd = fd
		p.dropReads = false
		p.log.LogAttrs(context.Background(), slog.LevelInfo, "port opened", slog.String("path", p.path))
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, p.id), FileOpened))
}

// Close shuts down the device without publishing pending read replies.
func (p *port) Close() {
	p.closePort(true)
}

// closePort retires the open handle before waking its reader. An explicit
// close answers pending reads with STATUS_CANCELLED before DR_CLOSE_RSP.
// No worker may still be reading when the device can be opened again.
func (p *port) closePort(shutdown bool) {
	p.life.Lock()
	defer p.life.Unlock()
	p.mu.Lock()
	fd, file, done := p.fd, p.file, p.readDone
	p.fd, p.file = invalidPortHandle, nil
	p.dropReads = shutdown
	p.readAborts++
	p.unread = nil
	if p.stopRetry != nil {
		close(p.stopRetry)
		p.stopRetry = nil
	}
	p.writeCancels++
	p.mu.Unlock()
	if fd == invalidPortHandle {
		return
	}
	cancelPortIO(fd, file, done)
	var err error
	if file != nil {
		err = file.Close()
	} else {
		err = portClose(fd)
	}
	if err != nil {
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "port close failed", slog.Any("err", err))
		return
	}
	p.log.LogAttrs(context.Background(), slog.LevelInfo, "port closed")
}

// close answers IRP_MJ_CLOSE; DR_CLOSE_RSP carries 5 bytes of padding.
func (p *port) close(h *Handler, req *IORequest) {
	p.closePort(false)
	replyZeroed(h, req, StatusSuccess, lengthAndPadding)
}

// read answers IRP_MJ_READ: DR_READ_REQ's Length, Offset and 20 bytes of
// padding (MS-RDPEFS 2.2.1.4.3). Only the read at the front of the
// queue allocates a buffer. No read keeps the request's borrowed payload.
func (p *port) read(h *Handler, req *IORequest, readFn func(ph portHandle, buf []byte) (int, uint32)) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	if length > maxReadSize {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	r := queuedRead{h: h, deviceID: req.DeviceID, completion: req.CompletionID, length: int(length), read: readFn}
	if status := p.queueRead(r); status != StatusSuccess {
		replyZeroed(h, req, status, lengthField)
	}
}

// queuedRead reserves a place in the port's input stream.
type queuedRead struct {
	h          *Handler
	deviceID   uint32
	completion uint32
	length     int
	readAborts uint64
	read       func(portHandle, []byte) (int, uint32)
}

// queueRead charges both limits before starting any work.
func (p *port) queueRead(r queuedRead) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.fd == invalidPortHandle:
		return StatusInvalidDeviceRequest
	case len(p.reads) >= maxPortReads || p.readBytes+r.length > maxReadSize:
		return StatusInsufficientResources
	}
	r.readAborts = p.readAborts
	p.reads = append(p.reads, r)
	p.readBytes += r.length
	if p.readDone == nil {
		p.readDone = make(chan struct{})
		go p.runReads()
	}
	return StatusSuccess
}

// runReads takes reads in order. A receive abort or close retires the
// waiting reads without touching the device or allocating their buffers.
func (p *port) runReads() {
	for {
		p.mu.Lock()
		if len(p.reads) == 0 {
			close(p.readDone)
			p.readDone = nil
			p.mu.Unlock()
			return
		}
		r, ph := p.reads[0], p.current()
		p.mu.Unlock()

		var buf []byte
		n, status := 0, StatusCancelled
		if r.readAborts == ph.readAborts {
			buf = make([]byte, lengthField+r.length)
			n, status = r.read(ph, buf[lengthField:])
		}

		p.mu.Lock()
		p.reads[0] = queuedRead{}
		p.reads = p.reads[1:]
		p.readBytes -= r.length
		drop := p.dropReads
		if p.fd == invalidPortHandle {
			status = StatusCancelled
		}
		p.mu.Unlock()
		if drop {
			continue
		}
		if status != StatusSuccess && status != StatusTimeout {
			r.h.sendIOCompletion(r.deviceID, r.completion, status, make([]byte, lengthField))
			continue
		}
		binary.LittleEndian.PutUint32(buf, length32(buf[lengthField:lengthField+n]))
		r.h.sendIOCompletion(r.deviceID, r.completion, status, buf[:lengthField+n])
	}
}

// write answers IRP_MJ_WRITE: DR_WRITE_REQ's Length, Offset, 20 bytes of
// padding and the data (MS-RDPEFS 2.2.1.4.4). It queues a copy of the
// Length bytes, which writeFn writes after the writes queued before it,
// and answers with the number writeFn returns as written. When fewer
// arrived it queues none: a device must not get part of a command. A port
// can take indefinitely to accept data, and the session's reader must not
// wait for it.
func (p *port) write(h *Handler, req *IORequest, writeFn func(ph portHandle, data []byte) (int, uint32)) {
	data, ok := requestData(req.Payload, 0)
	if !ok {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	w := queuedWrite{h: h, deviceID: req.DeviceID, completion: req.CompletionID, data: slices.Clone(data), write: writeFn}
	if status := p.queueWrite(w, false); status != StatusSuccess {
		replyZeroed(h, req, status, lengthAndPadding)
	}
}

// queueWrite queues w for the port's open handle, ahead of the waiting
// writes when first is set, and starts a goroutine to run the queue
// unless one is running. It returns StatusSuccess once w is queued,
// StatusInvalidDeviceRequest when the port is closed, and
// StatusInsufficientResources when the queue is full.
func (p *port) queueWrite(w queuedWrite, first bool) uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.fd == invalidPortHandle:
		return StatusInvalidDeviceRequest
	case len(p.writes) >= maxQueuedWrites || p.queued > 0 && p.queued+len(w.data) > maxQueuedBytes:
		p.log.LogAttrs(context.Background(), slog.LevelWarn, "port write queue full",
			slog.Int("writes", len(p.writes)), slog.Int("bytes", p.queued))
		return StatusInsufficientResources
	}
	w.writeCancels = p.writeCancels
	if first {
		p.writes = slices.Insert(p.writes, 0, w)
	} else {
		p.writes = append(p.writes, w)
	}
	p.queued += len(w.data)
	if !p.writing {
		p.writing = true
		go p.runWrites()
	}
	return StatusSuccess
}

// runWrites writes the queued writes in order and answers each, until
// the queue is empty. A write queued before the port last closed or had
// its writes aborted is answered with STATUS_CANCELLED instead.
func (p *port) runWrites() {
	for {
		p.mu.Lock()
		if len(p.writes) == 0 {
			p.writing = false
			p.mu.Unlock()
			return
		}
		w := p.writes[0]
		p.writes[0] = queuedWrite{} // drop the queue's hold on the data
		p.writes = p.writes[1:]
		p.queued -= len(w.data)
		ph, current := p.current(), w.writeCancels == p.writeCancels && p.fd != invalidPortHandle
		p.mu.Unlock()
		if !current {
			w.answer(0, StatusCancelled)
			continue
		}
		w.answer(w.write(ph, w.data))
	}
}

// readOnce reads what has arrived, waiting for at least one byte.
func readOnce(ph portHandle, buf []byte) (int, uint32) {
	n, err := ph.read(buf)
	if err != nil && n <= 0 {
		return 0, StatusUnsuccessful
	}
	return max(n, 0), StatusSuccess
}

// writeAll writes data, retrying partial writes, and fails only when it
// wrote nothing. A write that fails part of the way reports what it
// wrote.
func writeAll(ph portHandle, data []byte) (int, uint32) {
	written := 0
	for written < len(data) {
		n, err := ph.write(data[written:])
		written += max(n, 0)
		if err != nil || n <= 0 {
			break
		}
	}
	if written == 0 && len(data) > 0 {
		return 0, StatusUnsuccessful
	}
	return written, StatusSuccess
}
