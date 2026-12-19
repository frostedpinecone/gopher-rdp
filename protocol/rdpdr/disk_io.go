package rdpdr

import "encoding/binary"

// handleRead processes IRP_MJ_READ.
func (d *DiskDevice) handleRead(h *Handler, req *IORequest) {
	if len(req.Payload) < 20 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	offset := binary.LittleEndian.Uint64(req.Payload[4:12])
	const maxReadSize = 16 * 1024 * 1024
	if length > maxReadSize {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	d.mu.Lock()
	of, ok := d.files[req.FileID]
	d.mu.Unlock()

	if !ok || of.f == nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}

	// Reuse read buffer to avoid per-read allocation.
	// Layout: length(4) + data, so read directly at offset 4.
	need := 4 + int(length)
	if cap(d.readBuf) < need {
		d.readBuf = make([]byte, need)
	}
	out := d.readBuf[:need]

	n, err := of.f.ReadAt(out[4:], int64(offset))
	if n == 0 && err != nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusEndOfFile, nil)
		return
	}

	// Response: length(4) + data
	binary.LittleEndian.PutUint32(out[0:4], uint32(n))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:4+n])
}

// handleWrite processes IRP_MJ_WRITE.
func (d *DiskDevice) handleWrite(h *Handler, req *IORequest) {
	if d.readOnly {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusAccessDenied, nil)
		return
	}

	if len(req.Payload) < 32 {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusInvalidParameter, nil)
		return
	}

	length := binary.LittleEndian.Uint32(req.Payload[0:4])
	offset := binary.LittleEndian.Uint64(req.Payload[4:12])
	// padding at [12:32]
	writeData := req.Payload[32:]
	if uint32(len(writeData)) < length {
		length = uint32(len(writeData))
	}

	d.mu.Lock()
	of, ok := d.files[req.FileID]
	d.mu.Unlock()

	if !ok || of.f == nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNoSuchFile, nil)
		return
	}

	n, err := of.f.WriteAt(writeData[:length], int64(offset))
	if err != nil {
		h.sendIOCompletion(req.DeviceID, req.CompletionID, osErrToNTStatus(err), nil)
		return
	}

	// Response: length(4) + padding(1)
	var out [5]byte
	binary.LittleEndian.PutUint32(out[0:4], uint32(n))
	h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusSuccess, out[:])
}
