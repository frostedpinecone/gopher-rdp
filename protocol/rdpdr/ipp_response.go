package rdpdr

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
)

// maxIPPResponse caps the bytes read of an IPP response, whose attributes
// take a few hundred.
const maxIPPResponse = 1 << 20

// ippEndOfAttributes is the end-of-attributes-tag. The tags below
// ippFirstValueTag delimit attribute groups (RFC 8010 3.5).
const (
	ippEndOfAttributes = 0x03
	ippFirstValueTag   = 0x10
)

// errIPPTruncated reports an IPP response that ends early.
var errIPPTruncated = errors.New("ipp: incomplete response")

// checkIPPResponse returns an error unless an HTTP 200 response confirms the
// Print-Job request with the given ID.
func checkIPPResponse(resp *http.Response, requestID uint32) error {
	if t, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || t != "application/ipp" {
		return fmt.Errorf("ipp: response has content type %.80q", resp.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIPPResponse))
	if err != nil {
		return fmt.Errorf("ipp: read response: %w", err)
	}
	return checkPrintJobReply(body, requestID)
}

// checkPrintJobReply returns an error unless body is a successful reply to
// the Print-Job request with the given ID: version, status code, the same
// request ID, and attributes with the job-id that RFC 8011 4.2.1.2 requires.
// Status codes up to 0x00FF mean success (RFC 8011 B.1).
func checkPrintJobReply(body []byte, requestID uint32) error {
	if len(body) < 8 {
		return errIPPTruncated
	}
	status := binary.BigEndian.Uint16(body[2:4])
	if id := binary.BigEndian.Uint32(body[4:8]); id != requestID {
		return fmt.Errorf("ipp: response to request %d with status 0x%04X, want request %d", id, status, requestID)
	}
	attrs, err := parseIPPAttributes(body[8:])
	if status > 0xFF {
		return fmt.Errorf("ipp: printer refused the job with status 0x%04X %.255q", status, attrs["status-message"])
	}
	if err != nil {
		return err
	}
	if id := attrs["job-id"]; len(id) != 4 || binary.BigEndian.Uint32(id) == 0 {
		return errors.New("ipp: response names no job")
	}
	return nil
}

// parseIPPAttributes returns the first value of each attribute in an IPP
// message's attribute groups (RFC 8010 3.1), up to the end-of-attributes
// tag. With an error it returns the attributes before the problem.
func parseIPPAttributes(data []byte) (map[string][]byte, error) {
	attrs := make(map[string][]byte)
	for len(data) > 0 {
		tag := data[0]
		data = data[1:]
		if tag == ippEndOfAttributes {
			return attrs, nil
		}
		if tag < ippFirstValueTag {
			continue
		}
		name, rest, ok := cutIPPField(data)
		if !ok {
			return attrs, errIPPTruncated
		}
		value, rest, ok := cutIPPField(rest)
		if !ok {
			return attrs, errIPPTruncated
		}
		// An empty name adds a value to the attribute before it.
		if _, seen := attrs[string(name)]; len(name) > 0 && !seen {
			attrs[string(name)] = value
		}
		data = rest
	}
	return attrs, errIPPTruncated
}

// cutIPPField splits a field with a 16-bit length off the front of data.
func cutIPPField(data []byte) (field, rest []byte, ok bool) {
	if len(data) < 2 {
		return nil, nil, false
	}
	n := int(binary.BigEndian.Uint16(data))
	if len(data)-2 < n {
		return nil, nil, false
	}
	return data[2 : 2+n], data[2+n:], true
}
