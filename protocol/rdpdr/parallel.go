// Parallel port redirection device (MS-RDPESP), which answers no IOCTLs.

package rdpdr

import "log/slog"

// ParallelDevice represents a redirected parallel port.
type ParallelDevice struct {
	port
}

// NewParallelDevice creates a new parallel port device.
func NewParallelDevice(id uint32, name, path string, log *slog.Logger) *ParallelDevice {
	return &ParallelDevice{port: newPort(id, name, path, log)}
}

// Type returns DeviceTypeParallel.
func (p *ParallelDevice) Type() uint32 { return DeviceTypeParallel }

// HandleIRP dispatches an I/O request to the appropriate handler.
func (p *ParallelDevice) HandleIRP(h *Handler, req *IORequest) {
	switch req.MajorFn {
	case IrpCreate:
		p.create(h, req, p.openPort)
	case IrpClose:
		p.close(h, req)
	case IrpRead:
		p.read(h, req, readOnce)
	case IrpWrite:
		p.write(h, req, writeAll)
	case IrpDeviceControl:
		// No IOCTLs: success with no output.
		replyZeroed(h, req, StatusSuccess, lengthField)
	default:
		h.sendIOCompletion(req.DeviceID, req.CompletionID, StatusNotSupported, nil)
	}
}
