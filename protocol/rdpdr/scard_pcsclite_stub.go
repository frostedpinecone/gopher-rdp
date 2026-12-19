//go:build !linux && !darwin

package rdpdr

import "errors"

// NewPCSCLiteBackend returns an error: pcsc-lite runs on Linux and
// macOS only.
func NewPCSCLiteBackend(_ string) (*PCSCLiteBackend, error) {
	return nil, errors.New("pcsclite not supported on this platform")
}

// PCSCLiteBackend stands in for the pcsc-lite backend where it cannot
// run; every call fails with SCARD_E_NO_SERVICE.
type PCSCLiteBackend struct{}

// EstablishContext fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) EstablishContext(uint32) (uint32, uint32) { return 0, ScardENoService }

// ReleaseContext fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) ReleaseContext(uint32) uint32 { return ScardENoService }

// IsValidContext fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) IsValidContext(uint32) uint32 { return ScardENoService }

// ListReaders fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) ListReaders(uint32, []byte) ([]byte, uint32) {
	return nil, ScardENoService
}

// GetStatusChange fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) GetStatusChange(uint32, uint32, []ScardReaderState) ([]ScardReaderState, uint32) {
	return nil, ScardENoService
}

// Connect fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Connect(uint32, string, uint32, uint32) (uint32, uint32, uint32) {
	return 0, 0, ScardENoService
}

// Disconnect fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Disconnect(uint32, uint32) uint32 { return ScardENoService }

// Reconnect fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Reconnect(uint32, uint32, uint32, uint32) (uint32, uint32) {
	return 0, ScardENoService
}

// BeginTransaction fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) BeginTransaction(uint32) uint32 { return ScardENoService }

// EndTransaction fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) EndTransaction(uint32, uint32) uint32 { return ScardENoService }

// Status fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Status(uint32) (string, uint32, uint32, []byte, uint32) {
	return "", 0, 0, nil, ScardENoService
}

// Transmit fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Transmit(uint32, []byte, []byte) ([]byte, []byte, uint32) {
	return nil, nil, ScardENoService
}

// Control fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Control(uint32, uint32, []byte) ([]byte, uint32) {
	return nil, ScardENoService
}

// GetAttrib fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) GetAttrib(uint32, uint32) ([]byte, uint32) {
	return nil, ScardENoService
}

// Cancel fails with SCARD_E_NO_SERVICE.
func (*PCSCLiteBackend) Cancel(uint32) uint32 { return ScardENoService }

// Close does nothing.
func (*PCSCLiteBackend) Close() error { return nil }
