package rdpdr

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// printerHarness is a handler with one redirected printer that records
// the messages it sends.
type printerHarness struct {
	t    *testing.T
	h    *Handler
	dev  *PrinterDevice
	sent chan []byte
}

// newPrinterHarness redirects printer "TestPrn" with the given output
// directory and IPP URL, either of which may be empty.
func newPrinterHarness(t *testing.T, outDir, ippURL string) *printerHarness {
	t.Helper()
	ph := &printerHarness{t: t, sent: make(chan []byte, 16)}
	ph.h = NewHandler(func(p []byte) error {
		ph.sent <- slices.Clone(p)
		return nil
	}, slog.New(slog.DiscardHandler), "PC")
	ph.dev = NewPrinterDevice(1, "TestPrn", "Driver", outDir, ippURL, false, slog.New(slog.DiscardHandler))
	return ph
}

// request sends one request and returns the status and the output after
// the DR_DEVICE_IOCOMPLETION header of the next message sent, failing
// when there is none within 10 seconds or another one is waiting.
func (ph *printerHarness) request(major, fileID uint32, payload []byte) (status uint32, out []byte) {
	ph.t.Helper()
	ph.dev.HandleIRP(ph.h, &IORequest{DeviceID: 1, FileID: fileID, CompletionID: 9, MajorFn: major, Payload: payload})
	var msg []byte
	select {
	case msg = <-ph.sent:
	case <-time.After(10 * time.Second):
		ph.t.Fatalf("request %d got no reply", major)
	}
	if len(msg) < 16 || len(ph.sent) != 0 {
		ph.t.Fatalf("request %d sent %x and %d more", major, msg, len(ph.sent))
	}
	return binary.LittleEndian.Uint32(msg[12:16]), msg[16:]
}

// ippAttribute is one attribute of an IPP request (RFC 8010 3.1.4).
type ippAttribute struct {
	tag         byte
	name, value string
}

// ippRequest is a recorded IPP request: its header fields, operation
// attributes and document.
type ippRequest struct {
	operation uint16
	requestID uint32
	attrs     []ippAttribute
	document  []byte
}

// parseIPP reads an IPP Print-Job request: version 2.0, operation and
// request ID, the operation attributes group and the document after the
// end-of-attributes tag.
func parseIPP(t *testing.T, body []byte) ippRequest {
	t.Helper()
	if len(body) < 9 || body[0] != 2 || body[1] != 0 || body[8] != 0x01 {
		t.Fatalf("IPP request %x", body)
	}
	r := ippRequest{operation: binary.BigEndian.Uint16(body[2:4]), requestID: binary.BigEndian.Uint32(body[4:8])}
	rest := body[9:]
	for len(rest) > 0 && rest[0] != 0x03 {
		if len(rest) < 3 {
			t.Fatalf("attribute %x", rest)
		}
		nameLen := int(binary.BigEndian.Uint16(rest[1:3]))
		if len(rest) < 5+nameLen {
			t.Fatalf("attribute %x", rest)
		}
		valueLen := int(binary.BigEndian.Uint16(rest[3+nameLen : 5+nameLen]))
		if len(rest) < 5+nameLen+valueLen {
			t.Fatalf("attribute %x", rest)
		}
		r.attrs = append(r.attrs, ippAttribute{rest[0], string(rest[3 : 3+nameLen]), string(rest[5+nameLen : 5+nameLen+valueLen])})
		rest = rest[5+nameLen+valueLen:]
	}
	if len(rest) == 0 {
		t.Fatal("no end-of-attributes tag")
	}
	r.document = rest[1:]
	return r
}

// ippServer records the bodies of the IPP requests it receives and
// answers with status and an IPP reply that accepts the job. It parses
// nothing itself: a failure on the handler's goroutine would leave the
// client without a response.
type ippServer struct {
	*httptest.Server
	t      *testing.T
	mu     sync.Mutex
	bodies [][]byte
}

// newIPPServer starts an IPP server that answers every request with status.
func newIPPServer(t *testing.T, status int) *ippServer {
	t.Helper()
	s := &ippServer{t: t}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Content-Type") != "application/ipp" {
			t.Errorf("IPP request: %v, content type %q", err, r.Header.Get("Content-Type"))
		}
		s.mu.Lock()
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/ipp")
		w.WriteHeader(status)
		if len(body) >= 8 {
			if _, err := w.Write(ippReply(0, binary.BigEndian.Uint32(body[4:8]), acceptedJob)); err != nil {
				t.Errorf("IPP reply: %v", err)
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// received returns the requests the server has received, parsed on the
// test's goroutine.
func (s *ippServer) received() []ippRequest {
	s.t.Helper()
	s.mu.Lock()
	bodies := slices.Clone(s.bodies)
	s.mu.Unlock()
	requests := make([]ippRequest, 0, len(bodies))
	for _, b := range bodies {
		requests = append(requests, parseIPP(s.t, b))
	}
	return requests
}

// TestPrinterRequests checks the replies to print job requests, that a
// write keeps at most its Length of data, that a job's data is saved on
// close, and that an empty job saves nothing.
func TestPrinterRequests(t *testing.T) {
	outDir := t.TempDir()
	ph := newPrinterHarness(t, outDir, "")
	tests := []struct {
		name    string
		major   uint32
		fileID  uint32
		payload []byte
		want    []byte
	}{
		{"create", IrpCreate, 0, nil, append(le32(0), FileCreated)},
		{"create another", IrpCreate, 0, nil, append(le32(1), FileCreated)},
		{"write", IrpWrite, 0, writeReq(0, []byte("Hello")), append(le32(5), 0)},
		{"write past Length", IrpWrite, 0, slices.Concat(le32(2), make([]byte, 28), []byte("xyz")), append(le32(2), 0)},
		{"device control", IrpDeviceControl, 0, make([]byte, 32), le32(0)},
		{"close", IrpClose, 0, nil, make([]byte, 5)},
		{"close the empty job", IrpClose, 1, nil, make([]byte, 5)},
	}
	for _, tt := range tests {
		if status, out := ph.request(tt.major, tt.fileID, tt.payload); status != StatusSuccess || !bytes.Equal(out, tt.want) {
			t.Errorf("%s: status %#x, output %x; want %x", tt.name, status, out, tt.want)
		}
	}
	files, err := filepath.Glob(filepath.Join(outDir, "*"))
	if err != nil || len(files) != 1 || !strings.HasPrefix(filepath.Base(files[0]), "TestPrn_") || !strings.HasSuffix(files[0], "_000.prn") {
		t.Fatalf("saved %q, %v", files, err)
	}
	if data, err := os.ReadFile(files[0]); err != nil || string(data) != "Helloxy" {
		t.Errorf("job holds %q, %v", data, err)
	}
}

// TestPrinterIPPAttributes checks the operation attributes of the IPP
// Print-Job requests for two jobs, which get request IDs 1 and 2, and
// that a job the IPP server refuses is still saved.
func TestPrinterIPPAttributes(t *testing.T) {
	srv := newIPPServer(t, http.StatusInternalServerError)
	outDir := t.TempDir()
	ph := newPrinterHarness(t, outDir, srv.URL)
	for _, doc := range []string{"first", "second"} {
		_, out := ph.request(IrpCreate, 0, nil)
		id := binary.LittleEndian.Uint32(out[0:4])
		ph.request(IrpWrite, id, writeReq(0, []byte(doc)))
		if status, _ := ph.request(IrpClose, id, nil); status != StatusSuccess {
			t.Errorf("close: status %#x", status)
		}
	}
	got := srv.received()
	if len(got) != 2 {
		t.Fatalf("IPP server received %d requests", len(got))
	}
	for i, r := range got {
		want := []ippAttribute{
			{0x47, "attributes-charset", "utf-8"},
			{0x48, "attributes-natural-language", "en"},
			{0x45, "printer-uri", srv.URL},
			{0x49, "document-format", "application/octet-stream"},
		}
		if r.operation != 0x0002 || r.requestID != uint32(i+1) || len(r.attrs) != 5 || !slices.Equal(r.attrs[:4], want) ||
			r.attrs[4].tag != 0x42 || r.attrs[4].name != "job-name" || !strings.HasPrefix(r.attrs[4].value, "TestPrn_") {
			t.Errorf("request %d: %+v", i+1, r)
		}
		if want := []string{"first", "second"}[i]; string(r.document) != want {
			t.Errorf("request %d carried %q", i+1, r.document)
		}
	}
	if files, err := filepath.Glob(filepath.Join(outDir, "*.prn")); err != nil || len(files) != 2 {
		t.Errorf("saved %q, %v", files, err)
	}
}
