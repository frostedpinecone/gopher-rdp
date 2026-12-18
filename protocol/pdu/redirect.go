package pdu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf16"
)

// Share Control PDU types for server redirection.
const (
	TypeRedirect         uint16 = 0x0014 // type=4, version=0x0010
	TypeEnhancedRedirect uint16 = 0x001A // type=10, version=0x0010
)

// Redirection flags (MS-RDPBCGR 2.2.13.1).
const (
	LBTargetNetAddress      uint32 = 0x00000001
	LBLoadBalanceInfo       uint32 = 0x00000002
	LBUsername              uint32 = 0x00000004
	LBDomain                uint32 = 0x00000008
	LBPassword              uint32 = 0x00000010
	LBDontStoreUsername     uint32 = 0x00000020
	LBSmartcardLogon        uint32 = 0x00000040
	LBNoRedirect            uint32 = 0x00000080
	LBTargetFQDN            uint32 = 0x00000100
	LBTargetNetBIOS         uint32 = 0x00000200
	LBTargetNetAddresses    uint32 = 0x00000800
	LBClientTSVURL          uint32 = 0x00001000
	LBServerTSVCapable      uint32 = 0x00002000
	LBPasswordIsPKEncrypted uint32 = 0x00004000
	LBRedirectionGUID       uint32 = 0x00008000
	LBTargetCertificate     uint32 = 0x00010000
)

// RedirectInfo holds parsed Server Redirection PDU fields.
type RedirectInfo struct {
	SessionID       uint32 // only set for enhanced redirect
	Flags           uint32
	Server          string // target server (from LBTargetNetAddress or LBTargetFQDN)
	Domain          string
	Username        string
	Password        []byte // opaque redirection password/cookie
	LoadBalanceInfo []byte // load balancer routing token
}

// DecodeRedirectPDU parses the bytes after the Share Control Header.
// Set enhanced for type 10, which carries an extra session header.
func DecodeRedirectPDU(data []byte, enhanced bool) (*RedirectInfo, error) {
	if len(data) < 2 {
		return nil, errors.New("redirect PDU too short for padding")
	}
	data = data[2:]

	ri := &RedirectInfo{}
	if enhanced {
		if len(data) < 8 {
			return nil, errors.New("redirect PDU too short for enhanced header")
		}
		// The identifier and total length precede the session ID.
		ri.SessionID = binary.LittleEndian.Uint32(data[4:])
		data = data[8:]
	}
	if len(data) < 4 {
		return nil, errors.New("redirect PDU too short for flags")
	}
	ri.Flags = binary.LittleEndian.Uint32(data)
	if err := ri.decodeFields(data[4:]); err != nil {
		return nil, err
	}
	if ri.Flags&LBNoRedirect != 0 {
		ri.Server = ""
	}
	return ri, nil
}

// decodeFields reads length-prefixed fields in wire order. The FQDN,
// when present, replaces the earlier network address.
func (ri *RedirectInfo) decodeFields(data []byte) error {
	fields := [...]struct {
		flag uint32
		name string
		text *string
		blob *[]byte
	}{
		{LBTargetNetAddress, "TargetNetAddress", &ri.Server, nil},
		{LBLoadBalanceInfo, "LoadBalanceInfo", nil, &ri.LoadBalanceInfo},
		{LBUsername, "username", &ri.Username, nil},
		{LBDomain, "domain", &ri.Domain, nil},
		{LBPassword, "password", nil, &ri.Password},
		{LBTargetFQDN, "TargetFQDN", &ri.Server, nil},
	}
	for _, field := range fields {
		if ri.Flags&field.flag == 0 {
			continue
		}
		if len(data) < 4 {
			return fmt.Errorf("%s: truncated at length", field.name)
		}
		size := binary.LittleEndian.Uint32(data)
		data = data[4:]
		if uint64(size) > uint64(len(data)) {
			return fmt.Errorf("%s: truncated at data (need %d, have %d)", field.name, size, len(data))
		}
		if field.text != nil {
			*field.text = decodeUTF16(data[:size])
		} else {
			*field.blob = bytes.Clone(data[:size])
		}
		data = data[size:]
	}
	return nil
}

// decodeUTF16 converts a null-terminated UTF-16LE byte slice to a Go string.
func decodeUTF16(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	n := len(b) / 2
	u16s := make([]uint16, n)
	for i := range n {
		u16s[i] = binary.LittleEndian.Uint16(b[i*2 : i*2+2])
	}
	// Strip null terminator
	if len(u16s) > 0 && u16s[len(u16s)-1] == 0 {
		u16s = u16s[:len(u16s)-1]
	}
	return string(utf16.Decode(u16s))
}
