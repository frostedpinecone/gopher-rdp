// Serial and parallel port redirection (MS-RDPESP) shares how a port is opened,
// read, written and closed; the platform files supply the system calls.

package rdpdr

import (
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"sync"
)

// port is a redirected serial or parallel port: its handle and the
// requests both kinds of port answer alike.
type port struct {
	id   uint32
	name string // e.g. "COM3" or "LPT1"
	path string // e.g. "/dev/ttyUSB0" or "COM3"
	log  *slog.Logger
	mu   sync.Mutex
	fd   uintptr  // platform handle, invalidPortHandle when closed
	file *os.File // owns fd when set, so that reads and writes can wait with deadlines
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
func (p *port) handle() (uintptr, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fd, p.fd != invalidPortHandle
}

// create answers IRP_MJ_CREATE: it opens the port with open unless it is
// open already, and returns the device ID as the file ID.
func (p *port) create(h *Handler, req *IORequest, open func() (uintptr, error)) {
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
		p.log.LogAttrs(context.Background(), slog.LevelInfo, "port opened", slog.String("path", p.path))
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, p.id), FileOpened))
}

// Close closes the port's handle if it is open, logging a failure.
func (p *port) Close() {
	p.mu.Lock()
	fd, file := p.fd, p.file
	p.fd, p.file = invalidPortHandle, nil
	p.mu.Unlock()
	if fd == invalidPortHandle {
		return
	}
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
	p.Close()
	replyZeroed(h, req, StatusSuccess, lengthAndPadding)
}

// read answers IRP_MJ_READ: DR_READ_REQ's Length, Offset and 20 bytes of
// padding (MS-RDPEFS 2.2.1.4.3); a port ignores the offset. Reads of more
// than maxReadSize are refused before a buffer is reserved. readFn reads
// into the buffer and returns the bytes read and the completion status;
// the read runs in a goroutine, since a port can wait for data
// indefinitely.
func (p *port) read(h *Handler, req *IORequest, readFn func(fd uintptr, buf []byte) (int, uint32)) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	if length > maxReadSize {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	fd, ok := p.handle()
	if !ok {
		replyZeroed(h, req, StatusInvalidDeviceRequest, lengthField)
		return
	}
	go func() {
		buf := make([]byte, 4+int(length))
		n, status := readFn(fd, buf[4:])
		if status != StatusSuccess && status != StatusTimeout {
			replyZeroed(h, req, status, lengthField)
			return
		}
		binary.LittleEndian.PutUint32(buf[0:4], length32(buf[4:4+n]))
		h.sendIOCompletion(req.DeviceID, req.CompletionID, status, buf[:4+n])
	}()
}

// write answers IRP_MJ_WRITE: DR_WRITE_REQ's Length, Offset, 20 bytes of
// padding and the data (MS-RDPEFS 2.2.1.4.4). It writes at most Length
// bytes of the data that arrived with writeFn, which returns the number
// written and the completion status, and answers with that number.
func (p *port) write(h *Handler, req *IORequest, writeFn func(fd uintptr, data []byte) (int, uint32)) {
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	data := req.Payload[32:]
	if int64(length) < int64(len(data)) {
		data = data[:length]
	}
	fd, ok := p.handle()
	if !ok {
		replyZeroed(h, req, StatusInvalidDeviceRequest, lengthAndPadding)
		return
	}
	written, status := writeFn(fd, data)
	if status != StatusSuccess && status != StatusTimeout {
		replyZeroed(h, req, status, lengthAndPadding)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, status,
		append(binary.LittleEndian.AppendUint32(nil, length32(data[:written])), 0))
}

// readOnce reads what has arrived, waiting for at least one byte.
func readOnce(fd uintptr, buf []byte) (int, uint32) {
	n, err := portRead(fd, buf)
	if err != nil && n <= 0 {
		return 0, StatusUnsuccessful
	}
	return max(n, 0), StatusSuccess
}

// writeAll writes data, retrying partial writes, and fails only when it
// wrote nothing.
func writeAll(fd uintptr, data []byte) (int, uint32) {
	written := 0
	for written < len(data) {
		n, err := portWrite(fd, data[written:])
		if err != nil || n <= 0 {
			if written == 0 {
				return 0, StatusUnsuccessful
			}
			break
		}
		written += n
	}
	return written, StatusSuccess
}
