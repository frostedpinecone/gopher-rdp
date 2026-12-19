package rdpdr

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
)

// maxReadSize is the most a read request may ask for, so that a server
// cannot make the client reserve gigabytes.
const maxReadSize = 16 << 20

// handleRead processes IRP_MJ_READ: DR_READ_REQ's Length, Offset and 20
// bytes of padding (MS-RDPEFS 2.2.1.4.3). A successful read returns at
// least one byte (MS-RDPEFS 2.2.3.4.3), so a read at the end of the file
// fails with STATUS_END_OF_FILE.
func (d *DiskDevice) handleRead(h *Handler, req *IORequest) {
	if len(req.Payload) < 20 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	offset := binary.LittleEndian.Uint64(req.Payload[4:12])
	if length > maxReadSize || offset > math.MaxInt64 {
		replyZeroed(h, req, StatusInvalidParameter, lengthField)
		return
	}
	of, ok := d.file(req.FileID)
	if !ok {
		replyZeroed(h, req, StatusNoSuchFile, lengthField)
		return
	}

	// Reuse the read buffer: Length(4), then the data read in place.
	need := 4 + int(length)
	if cap(d.readBuf) < need {
		d.readBuf = make([]byte, need)
	}
	out := d.readBuf[:need]
	n, err := of.f.ReadAt(out[4:], int64(offset))
	if n == 0 && err != nil {
		status := StatusEndOfFile
		if !errors.Is(err, io.EOF) {
			status = osErrToNTStatus(err)
		}
		replyZeroed(h, req, status, lengthField)
		return
	}
	binary.LittleEndian.PutUint32(out[0:4], length32(out[4:4+n]))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:4+n])
}

// handleWrite processes IRP_MJ_WRITE: DR_WRITE_REQ's Length, Offset, 20
// bytes of padding and the data (MS-RDPEFS 2.2.1.4.4). It writes at most
// Length bytes of the data that arrived, and answers with the number
// written and a byte of padding.
func (d *DiskDevice) handleWrite(h *Handler, req *IORequest) {
	if d.readOnly {
		replyZeroed(h, req, StatusAccessDenied, lengthAndPadding)
		return
	}
	if len(req.Payload) < 32 {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	offset := binary.LittleEndian.Uint64(req.Payload[4:12])
	if offset > math.MaxInt64 {
		replyZeroed(h, req, StatusInvalidParameter, lengthAndPadding)
		return
	}
	data := req.Payload[32:]
	if int64(length) < int64(len(data)) {
		data = data[:length]
	}
	of, ok := d.file(req.FileID)
	if !ok {
		replyZeroed(h, req, StatusNoSuchFile, lengthAndPadding)
		return
	}
	n, err := of.f.WriteAt(data, int64(offset))
	if err != nil {
		replyZeroed(h, req, osErrToNTStatus(err), lengthAndPadding)
		return
	}
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess,
		append(binary.LittleEndian.AppendUint32(nil, length32(data[:n])), 0))
}
