package rdpdr

import (
	"bytes"
	"encoding/binary"
	"io"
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

// acceptedJob is the job attributes group of a Print-Job reply: job-uri,
// job-id 7, job-state pending and job-state-reasons.
var acceptedJob = slices.Concat([]byte{0x02},
	ippAttr(0x45, "job-uri", "ipp://printer.example/jobs/7"),
	ippAttr(0x21, "job-id", "\x00\x00\x00\x07"),
	ippAttr(0x23, "job-state", "\x00\x00\x00\x03"),
	ippAttr(0x44, "job-state-reasons", "none"))

// ippAttr encodes one IPP attribute of a reply (RFC 8010 3.1.4).
func ippAttr(tag byte, name, value string) []byte {
	return slices.Concat([]byte{tag}, binary.BigEndian.AppendUint16(nil, uint16(len(name))), []byte(name),
		binary.BigEndian.AppendUint16(nil, uint16(len(value))), []byte(value))
}

// ippReply encodes an IPP reply with the operation attributes every reply
// has, followed by more attributes and the end-of-attributes tag.
func ippReply(status uint16, requestID uint32, more []byte) []byte {
	return slices.Concat([]byte{2, 0}, binary.BigEndian.AppendUint16(nil, status), binary.BigEndian.AppendUint32(nil, requestID),
		[]byte{0x01}, ippAttr(0x47, "attributes-charset", "utf-8"), ippAttr(0x48, "attributes-natural-language", "en"),
		more, []byte{0x03})
}

// print sends a job with the given data and returns the status of its
// close, whose reply must have its five bytes of padding.
func (ph *printerHarness) print(data string) uint32 {
	ph.t.Helper()
	status, out := ph.request(IrpCreate, 0, nil)
	if status != StatusSuccess || len(out) != 5 {
		ph.t.Fatalf("create: status %#x, output %x", status, out)
	}
	id := binary.LittleEndian.Uint32(out)
	if status, _ := ph.request(IrpWrite, id, writeReq(0, []byte(data))); status != StatusSuccess {
		ph.t.Fatalf("write: status %#x", status)
	}
	status, out = ph.request(IrpClose, id, nil)
	if !bytes.Equal(out, make([]byte, 5)) {
		ph.t.Errorf("close: output %x", out)
	}
	return status
}

// savedJobs returns the contents of the files in dir, sorted.
func savedJobs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	jobs := make([]string, 0, len(entries))
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, string(data))
	}
	slices.Sort(jobs)
	return jobs
}

// TestWriteNewFile checks that files saved under one name, also at the
// same time, get names of their own and leave an existing file alone.
func TestWriteNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "job.prn")
	if err := os.WriteFile(path, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := writeNewFile(path, []byte("a")); err != nil || got != filepath.Join(dir, "job_2.prn") {
		t.Errorf("wrote %q, %v", got, err)
	}
	var wg sync.WaitGroup
	const writers = 20
	want := append(make([]string, 0, writers+2), "a", "existing")
	for i := range writers {
		data := strings.Repeat("b", i+1)
		want = append(want, data)
		wg.Go(func() {
			if _, err := writeNewFile(path, []byte(data)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	slices.Sort(want)
	if got := savedJobs(t, dir); !slices.Equal(got, want) {
		t.Errorf("saved %q, want %q", got, want)
	}
}

// TestPrinterSessionsShareDirectory checks two sessions that save their
// first job for a printer of the same name to one directory.
func TestPrinterSessionsShareDirectory(t *testing.T) {
	dir := t.TempDir()
	first, second := newPrinterHarness(t, dir, ""), newPrinterHarness(t, dir, "")
	for _, ph := range []*printerHarness{first, second} {
		ph.request(IrpCreate, 0, nil)
	}
	// The same second, whatever the clock said at the creates.
	second.dev.jobs[0].path = first.dev.jobs[0].path
	for i, ph := range []*printerHarness{first, second} {
		ph.request(IrpWrite, 0, writeReq(0, []byte{'1' + byte(i)}))
		if status, _ := ph.request(IrpClose, 0, nil); status != StatusSuccess {
			t.Errorf("close: status %#x", status)
		}
	}
	if got := savedJobs(t, dir); !slices.Equal(got, []string{"1", "2"}) {
		t.Errorf("saved %q", got)
	}
}

// TestPrinterDeliveryStatus checks the status of a job's close for each
// outcome at the printer's destinations: it fails when no destination took
// the job, and each configured one gets it whatever the other did.
func TestPrinterDeliveryStatus(t *testing.T) {
	const none, works, fails = 0, 1, 2
	for _, tt := range []struct {
		name      string
		file, ipp int
		status    uint32
	}{
		{"file", works, none, StatusSuccess},
		{"file fails", fails, none, StatusUnsuccessful},
		{"IPP", none, works, StatusSuccess},
		{"IPP fails", none, fails, StatusUnsuccessful},
		{"both", works, works, StatusSuccess},
		{"both, file fails", fails, works, StatusSuccess},
		{"both, IPP fails", works, fails, StatusSuccess},
		{"both fail", fails, fails, StatusUnsuccessful},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dir, url string
			if tt.file != none {
				dir = t.TempDir()
			}
			if tt.file == fails {
				dir = filepath.Join(dir, "missing")
			}
			srv := newIPPServer(t, map[int]int{none: http.StatusOK, works: http.StatusOK, fails: http.StatusInternalServerError}[tt.ipp])
			if tt.ipp != none {
				url = srv.URL
			}
			if status := newPrinterHarness(t, dir, url).print("doc"); status != tt.status {
				t.Errorf("close: status %#x, want %#x", status, tt.status)
			}
			if tt.file == works {
				if got := savedJobs(t, dir); !slices.Equal(got, []string{"doc"}) {
					t.Errorf("saved %q", got)
				}
			}
			if got := srv.received(); (len(got) == 1) != (tt.ipp != none) || (len(got) == 1 && string(got[0].document) != "doc") {
				t.Errorf("the IPP server received %+v", got)
			}
		})
	}
}

// TestPrinterDroppedJobStatus checks that closing a job that was dropped
// for its size fails, and that an empty job's close succeeds.
func TestPrinterDroppedJobStatus(t *testing.T) {
	ph := newPrinterHarness(t, t.TempDir(), "")
	ph.dev.maxBuffered = 2
	ph.request(IrpCreate, 0, nil)
	ph.request(IrpCreate, 0, nil)
	if status, _ := ph.request(IrpWrite, 0, writeReq(0, []byte("doc"))); status != StatusDiskFull {
		t.Fatalf("write: status %#x", status)
	}
	if status, _ := ph.request(IrpClose, 0, nil); status != StatusDiskFull {
		t.Errorf("closing the dropped job: status %#x", status)
	}
	if status, _ := ph.request(IrpClose, 1, nil); status != StatusSuccess {
		t.Errorf("closing the empty job: status %#x", status)
	}
}

// TestPrinterIncompleteWrite checks a write that carries less data than its
// Length, or no complete header: it fails, and its job is dropped with the
// data before it, so that neither destination gets a document with a gap.
// Another job goes on.
func TestPrinterIncompleteWrite(t *testing.T) {
	full := writeReq(0, []byte("page"))
	for name, short := range map[string][]byte{
		"last byte missing": full[:len(full)-1],
		"no data":           full[:32],
		"cut in the header": full[:31],
		"huge length":       slices.Concat(le32(0xffffffff), full[4:]),
	} {
		t.Run(name, func(t *testing.T) {
			dir, srv := t.TempDir(), newIPPServer(t, http.StatusOK)
			ph := newPrinterHarness(t, dir, srv.URL)
			ph.request(IrpCreate, 0, nil)
			if status, _ := ph.request(IrpWrite, 0, writeReq(0, []byte("header"))); status != StatusSuccess {
				t.Fatalf("complete write: status %#x", status)
			}
			for _, w := range [][]byte{short, full} {
				if status, out := ph.request(IrpWrite, 0, w); status != StatusInvalidParameter || !bytes.Equal(out, make([]byte, 5)) {
					t.Errorf("write of %d bytes: status %#x, output %x", len(w), status, out)
				}
			}
			if ph.dev.buffered != 0 {
				t.Errorf("still holding %d bytes", ph.dev.buffered)
			}
			if status, _ := ph.request(IrpClose, 0, nil); status != StatusInvalidParameter {
				t.Errorf("close: status %#x", status)
			}
			if status := ph.print("other"); status != StatusSuccess {
				t.Errorf("next job: status %#x", status)
			}
			if got := savedJobs(t, dir); !slices.Equal(got, []string{"other"}) {
				t.Errorf("saved %q", got)
			}
			if got := srv.received(); len(got) != 1 || string(got[0].document) != "other" {
				t.Errorf("submitted %+v", got)
			}
		})
	}
}

// TestIPPEndpoint checks the HTTP address behind each kind of printer URL.
func TestIPPEndpoint(t *testing.T) {
	for _, tt := range []struct{ printer, want string }{
		{"ipp://printer.example/ipp/print", "http://printer.example:631/ipp/print"},
		{"ipps://printer.example/ipp/print", "https://printer.example:631/ipp/print"},
		{"ipp://printer.example:8631/q", "http://printer.example:8631/q"},
		{"ipps://printer.example:443/q", "https://printer.example:443/q"},
		{"IPP://printer.example:/q", "http://printer.example:631/q"},
		{"ipp://[2001:db8::1]/q", "http://[2001:db8::1]:631/q"},
		{"ipps://[2001:db8::1]:8631/q", "https://[2001:db8::1]:8631/q"},
		{"ipp://[fe80::1%25eth0]/q", "http://[fe80::1%25eth0]:631/q"},
		{"ipp://printer.example/a%2Fb%20c?tray=2&x=%41", "http://printer.example:631/a%2Fb%20c?tray=2&x=%41"},
		{"ipp://printer.example", "http://printer.example:631"},
		{"http://127.0.0.1:631/printers/office", "http://127.0.0.1:631/printers/office"},
		{"http://printer.example/q", "http://printer.example/q"},
		{"https://printer.example/q", "https://printer.example/q"},
		{"ftp://printer.example/q", ""},
		{"printer.example/q", ""},
		{"ipp:///q", ""},
		{"ipp://:631/q", ""},
		{"ipp://printer.example:port/q", ""},
	} {
		got, err := ippEndpoint(tt.printer)
		if got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%s: %q, %v; want %q", tt.printer, got, err, tt.want)
		}
	}
}

// TestPrinterIPPScheme checks that a job for an ipp URL reaches the printer
// and that its printer-uri keeps the URL as configured.
func TestPrinterIPPScheme(t *testing.T) {
	srv := newIPPServer(t, http.StatusOK)
	printer := "ipp" + strings.TrimPrefix(srv.URL, "http") + "/printers/office"
	if status := newPrinterHarness(t, "", printer).print("doc"); status != StatusSuccess {
		t.Errorf("close: status %#x", status)
	}
	got := srv.received()
	if len(got) != 1 || !slices.Contains(got[0].attrs, ippAttribute{0x45, "printer-uri", printer}) {
		t.Errorf("received %+v", got)
	}
}

// TestPrinterTimeoutStatus checks that a job whose only printer does not
// answer in time fails, and that its archive is kept when it has one.
func TestPrinterTimeoutStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for _, tt := range []struct {
		dir    string
		status uint32
	}{{"", StatusUnsuccessful}, {dir, StatusSuccess}} {
		ph := newPrinterHarness(t, tt.dir, srv.URL)
		ph.dev.ippTimeout = 100 * time.Millisecond
		if status := ph.print("doc"); status != tt.status {
			t.Errorf("directory %q: status %#x, want %#x", tt.dir, status, tt.status)
		}
	}
	if got := savedJobs(t, dir); !slices.Equal(got, []string{"doc"}) {
		t.Errorf("saved %q", got)
	}
}

// ippReplyCases are replies to request 1 with the error they give, empty
// for one that confirms the job.
var ippReplyCases = []struct {
	name, contentType string
	body              []byte
	err               string
}{
	{"accepted", "application/ipp", ippReply(0, 1, acceptedJob), ""},
	{"accepted with parameters", "Application/IPP; charset=utf-8", ippReply(0, 1, acceptedJob), ""},
	{"accepted with substituted attributes", "application/ipp", ippReply(0x0001, 1, acceptedJob), ""},
	{"last success code", "application/ipp", ippReply(0x00FF, 1, acceptedJob), ""},
	{"first code past success", "application/ipp", ippReply(0x0100, 1, acceptedJob), "status 0x0100"},
	{"busy", "application/ipp", ippReply(0x0507, 1, ippAttr(0x41, "status-message", "come back later")), `status 0x0507 "come back later"`},
	{"refused and truncated", "application/ipp", ippReply(0x0400, 1, nil)[:12], "status 0x0400"},
	{"another request", "application/ipp", ippReply(0, 75, acceptedJob), "request 75"},
	{"web page", "text/html", ippReply(0, 1, acceptedJob), "content type"},
	{"no content type", "", ippReply(0, 1, acceptedJob), "content type"},
	{"empty", "application/ipp", nil, "incomplete"},
	{"header only", "application/ipp", ippReply(0, 1, nil)[:8], "incomplete"},
	{"no end tag", "application/ipp", bytes.TrimSuffix(ippReply(0, 1, acceptedJob), []byte{0x03}), "incomplete"},
	{"cut in a value", "application/ipp", ippReply(0, 1, acceptedJob)[:20], "incomplete"},
	{"no job", "application/ipp", ippReply(0, 1, nil), "names no job"},
	{"job 0", "application/ipp", ippReply(0, 1, ippAttr(0x21, "job-id", "\x00\x00\x00\x00")), "names no job"},
	{"short job ID", "application/ipp", ippReply(0, 1, ippAttr(0x21, "job-id", "\x07")), "names no job"},
}

// TestPrinterIPPReplies checks which HTTP 200 replies confirm a job, the
// error for the others, and the status of the job's close.
func TestPrinterIPPReplies(t *testing.T) {
	for _, tt := range ippReplyCases {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
				// A nil value keeps net/http from guessing a type.
				w.Header()["Content-Type"] = nil
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				if _, err := w.Write(tt.body); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			err := newPrinterHarness(t, "", srv.URL).dev.submitIPP(&printJob{buf: []byte("doc")})
			if (err == nil) != (tt.err == "") || (err != nil && !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("error %v, want %q", err, tt.err)
			}
			want := StatusSuccess
			if tt.err != "" {
				want = StatusUnsuccessful
			}
			if status := newPrinterHarness(t, "", srv.URL).print("doc"); status != want {
				t.Errorf("close: status %#x, want %#x", status, want)
			}
		})
	}
}

// FuzzPrintJobReply checks that no IPP reply crashes the client, and that
// one it takes as a confirmation has a success code and the request's ID.
func FuzzPrintJobReply(f *testing.F) {
	for _, tt := range ippReplyCases {
		f.Add(tt.body)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		defer func() {
			if v := recover(); v != nil {
				t.Fatalf("panicked: %v", v)
			}
		}()
		if checkPrintJobReply(body, 1) == nil && (len(body) < 8 || body[2] != 0 || !bytes.Equal(body[4:8], []byte{0, 0, 0, 1})) {
			t.Fatalf("confirmed by %x", body)
		}
	})
}
