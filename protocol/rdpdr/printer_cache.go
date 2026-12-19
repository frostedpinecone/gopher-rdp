package rdpdr

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
)

// Printer cache event IDs (MS-RDPEPC 2.2.2.3)
const (
	rdpdrAddPrinterEvent    uint32 = 0x00000001
	rdpdrUpdatePrinterEvent uint32 = 0x00000002
	rdpdrDeletePrinterEvent uint32 = 0x00000003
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

// handlePrnCacheAdd processes RDPDR_ADD_PRINTER_EVENT — server sends full
// printer configuration for the client to cache and include in future announces.
func (h *Handler) handlePrnCacheAdd(body []byte) {
	// PortDosName(8) + PnPNameLen(4) + DriverNameLen(4) + PrintNameLen(4) + CacheFieldsLen(4)
	if len(body) < 24 {
		return
	}
	portDosName := string(body[0:8])
	pnpNameLen := binary.LittleEndian.Uint32(body[8:12])
	driverNameLen := binary.LittleEndian.Uint32(body[12:16])
	printNameLen := binary.LittleEndian.Uint32(body[16:20])
	cacheFieldsLen := binary.LittleEndian.Uint32(body[20:24])
	body = body[24:]

	needed := int(pnpNameLen + driverNameLen + printNameLen + cacheFieldsLen)
	if len(body) < needed {
		return
	}

	off := pnpNameLen + driverNameLen
	printerName := ""
	if printNameLen > 0 {
		printerName = decodeUTF16LE(body[off : off+printNameLen])
	}

	off += printNameLen
	cacheData := body[off : off+cacheFieldsLen]

	h.log.LogAttrs(context.Background(), slog.LevelInfo, "printer cache add",
		slog.String("port", portDosName), slog.String("printer", printerName),
		slog.Int("cacheBytes", int(cacheFieldsLen)))

	// Store cached config on the matching PrinterDevice for future reconnects.
	h.mu.Lock()
	for _, dev := range h.devices {
		if dev.Type() == DeviceTypePrinter {
			pd := dev.(*PrinterDevice)
			if pd.name == printerName || portDosName != "" {
				cached := make([]byte, len(cacheData))
				copy(cached, cacheData)
				pd.mu.Lock()
				pd.cachedConfig = cached
				pd.mu.Unlock()
				break
			}
		}
	}
	h.mu.Unlock()
}

// handlePrnCacheUpdate processes RDPDR_UPDATE_PRINTER_EVENT.
func (h *Handler) handlePrnCacheUpdate(body []byte) {
	if len(body) < 8 {
		return
	}
	printNameLen := binary.LittleEndian.Uint32(body[0:4])
	configDataLen := binary.LittleEndian.Uint32(body[4:8])
	body = body[8:]

	needed := int(printNameLen + configDataLen)
	if len(body) < needed {
		return
	}

	printerName := ""
	if printNameLen > 0 {
		printerName = decodeUTF16LE(body[:printNameLen])
	}
	cacheData := body[printNameLen : printNameLen+configDataLen]

	h.log.LogAttrs(context.Background(), slog.LevelInfo, "printer cache update",
		slog.String("printer", printerName), slog.Int("cacheBytes", int(configDataLen)))

	h.mu.Lock()
	for _, dev := range h.devices {
		if dev.Type() == DeviceTypePrinter {
			pd := dev.(*PrinterDevice)
			if pd.name == printerName {
				cached := make([]byte, len(cacheData))
				copy(cached, cacheData)
				pd.mu.Lock()
				pd.cachedConfig = cached
				pd.mu.Unlock()
				break
			}
		}
	}
	h.mu.Unlock()
}
