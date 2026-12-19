package rdpdr

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"
)

// Printer cache event IDs (MS-RDPEPC 2.2.2.3)
const (
	// rdpdrAddPrinterEvent is RDPDR_ADD_PRINTER_EVENT.
	rdpdrAddPrinterEvent uint32 = 0x00000001
	// rdpdrUpdatePrinterEvent is RDPDR_UPDATE_PRINTER_EVENT.
	rdpdrUpdatePrinterEvent uint32 = 0x00000002
	// rdpdrDeletePrinterEvent is RDPDR_DELETE_PRINTER_EVENT.
	rdpdrDeletePrinterEvent uint32 = 0x00000003
	// rdpdrRenamePrinterEvent is RDPDR_RENAME_PRINTER_EVENT.
	rdpdrRenamePrinterEvent uint32 = 0x00000004
)

// handlePrinterComponent processes MS-RDPEPC printer-specific PDUs.
func (h *Handler) handlePrinterComponent(packetID uint16, body []byte) {
	if packetID != PakIDPrnCacheData {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown printer packet ID",
			slog.String("packetID", fmt.Sprintf("0x%04X", packetID)))
		return
	}
	if len(body) < 4 {
		return
	}
	eventID := binary.LittleEndian.Uint32(body[0:4])
	body = body[4:]

	switch eventID {
	case rdpdrAddPrinterEvent:
		h.handlePrnCacheAdd(body)
	case rdpdrUpdatePrinterEvent:
		h.handlePrnCacheUpdate(body)
	case rdpdrDeletePrinterEvent, rdpdrRenamePrinterEvent:
		h.log.LogAttrs(context.Background(), slog.LevelInfo, "printer cache event (ignored)",
			slog.String("event", fmt.Sprintf("0x%08X", eventID)))
	default:
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "unknown printer cache event",
			slog.String("eventID", fmt.Sprintf("0x%08X", eventID)))
	}
}

// handlePrnCacheAdd processes RDPDR_ADD_PRINTER_EVENT: PortDosName(8),
// PnPNameLen(4), DriverNameLen(4), PrintNameLen(4), CachedFieldsLen(4),
// then the PnP name, driver name, printer name and cached configuration.
// The configuration goes to the printer announced on PortDosName, or else
// to the printer with that name, for the client to send back when it
// announces the printer again.
func (h *Handler) handlePrnCacheAdd(body []byte) {
	if len(body) < 24 {
		return
	}
	le := binary.LittleEndian
	port := string(bytes.TrimRight(body[0:8], "\x00"))
	fields, ok := splitFields(body[24:], le.Uint32(body[8:12]), le.Uint32(body[12:16]), le.Uint32(body[16:20]), le.Uint32(body[20:24]))
	if !ok {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "printer cache add longer than its message")
		return
	}
	printerName := decodeUTF16LE(fields[2])
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "printer cache add",
		slog.String("port", port), slog.String("printer", printerName),
		slog.Int("cacheBytes", len(fields[3])))
	h.cachePrinterConfig(port, printerName, fields[3])
}

// handlePrnCacheUpdate processes RDPDR_UPDATE_PRINTER_EVENT:
// PrinterNameLen(4), ConfigDataLen(4), the printer name and the
// configuration, which goes to the printer with that name.
func (h *Handler) handlePrnCacheUpdate(body []byte) {
	if len(body) < 8 {
		return
	}
	fields, ok := splitFields(body[8:], binary.LittleEndian.Uint32(body[0:4]), binary.LittleEndian.Uint32(body[4:8]))
	if !ok {
		h.log.LogAttrs(context.Background(), slog.LevelWarn, "printer cache update longer than its message")
		return
	}
	printerName := decodeUTF16LE(fields[0])
	h.log.LogAttrs(context.Background(), slog.LevelInfo, "printer cache update",
		slog.String("printer", printerName), slog.Int("cacheBytes", len(fields[1])))
	h.cachePrinterConfig("", printerName, fields[1])
}

// splitFields cuts data into consecutive fields of the given lengths. It
// returns false when the lengths add up past data; it adds them in 64
// bits, so that 32-bit lengths cannot wrap around.
func splitFields(data []byte, lengths ...uint32) ([][]byte, bool) {
	var total uint64
	for _, n := range lengths {
		total += uint64(n)
	}
	if total > uint64(len(data)) {
		return nil, false
	}
	fields := make([][]byte, 0, len(lengths))
	for _, n := range lengths {
		fields = append(fields, data[:n])
		data = data[n:]
	}
	return fields, true
}

// cachePrinterConfig stores a copy of config on the printer announced on
// port or, when no printer is, on the printer named name.
func (h *Handler) cachePrinterConfig(port, name string, config []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ports := h.printerPortsLocked()
	var byName *PrinterDevice
	for _, dev := range h.sortedDevicesLocked() {
		pd, ok := dev.(*PrinterDevice)
		if !ok {
			continue
		}
		if port != "" && ports[pd.id] == port {
			pd.setCachedConfig(config)
			return
		}
		if byName == nil && pd.name == name {
			byName = pd
		}
	}
	if byName != nil {
		byName.setCachedConfig(config)
	}
}

// setCachedConfig keeps a copy of the configuration the server sent for
// the printer.
func (p *PrinterDevice) setCachedConfig(config []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cachedConfig = slices.Clone(config)
}
