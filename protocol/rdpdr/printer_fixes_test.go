package rdpdr

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPrinterErrorReplies checks that failed printer requests still carry
// their response's fields: a write to an unknown job, a short write, and
// a create past the 256-job limit.
func TestPrinterErrorReplies(t *testing.T) {
	ph := newPrinterHarness(t, "", "")
	if status, out := ph.request(IrpWrite, 99, writeReq(0, []byte("x"))); status != StatusInvalidDeviceRequest || !bytes.Equal(out, make([]byte, 5)) {
		t.Errorf("unknown job: status %#x, output %x", status, out)
	}
	if status, out := ph.request(IrpWrite, 0, make([]byte, 8)); status != StatusInvalidParameter || !bytes.Equal(out, make([]byte, 5)) {
		t.Errorf("short write: status %#x, output %x", status, out)
	}
	for range 256 {
		ph.request(IrpCreate, 0, nil)
	}
	if status, out := ph.request(IrpCreate, 0, nil); status != StatusTooManyOpenedFiles || !bytes.Equal(out, make([]byte, 5)) {
		t.Errorf("job limit: status %#x, output %x", status, out)
	}
}

// TestPrinterIPPLongAttribute checks that a job whose IPP attribute
// would not fit its 16-bit length is not submitted: a printer name of
// 70,000 characters makes the job name too long.
func TestPrinterIPPLongAttribute(t *testing.T) {
	srv := newIPPServer(t, http.StatusOK)
	ph := newPrinterHarness(t, "", srv.URL)
	ph.dev = NewPrinterDevice(1, strings.Repeat("P", 70000), "Driver", "", srv.URL, false, slog.New(slog.DiscardHandler))
	ph.request(IrpCreate, 0, nil)
	ph.request(IrpWrite, 0, writeReq(0, []byte("doc")))
	if status, _ := ph.request(IrpClose, 0, nil); status != StatusUnsuccessful {
		t.Errorf("close: status %#x", status)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.bodies) != 0 {
		t.Errorf("IPP server received %d requests", len(srv.bodies))
	}
}

// TestPrinterMemoryLimit checks the cap on print data held across open
// jobs: the write that would pass it fails with STATUS_DISK_FULL and
// drops its job, whose data then no longer counts; the dropped job takes
// no more data and saves nothing, while the other job goes on, and a
// closed job's data no longer counts.
func TestPrinterMemoryLimit(t *testing.T) {
	outDir := t.TempDir()
	ph := newPrinterHarness(t, outDir, "")
	ph.dev.maxBuffered = 8
	ph.request(IrpCreate, 0, nil)
	ph.request(IrpCreate, 0, nil)
	for _, tt := range []struct {
		name   string
		fileID uint32
		data   string
		status uint32
	}{
		{"first job", 0, "12345", StatusSuccess},
		{"second job", 1, "ab", StatusSuccess},
		{"second job past the cap", 1, "cde", StatusDiskFull},
		{"dropped job", 1, "f", StatusDiskFull},
		{"first job up to the cap", 0, "678", StatusSuccess},
	} {
		status, out := ph.request(IrpWrite, tt.fileID, writeReq(0, []byte(tt.data)))
		want := make([]byte, 5)
		if tt.status == StatusSuccess {
			want = append(le32(uint32(len(tt.data))), 0)
		}
		if status != tt.status || !bytes.Equal(out, want) {
			t.Errorf("%s: status %#x, output %x", tt.name, status, out)
		}
	}
	ph.request(IrpClose, 1, nil)
	ph.request(IrpClose, 0, nil)
	files, err := filepath.Glob(filepath.Join(outDir, "*.prn"))
	if err != nil || len(files) != 1 {
		t.Fatalf("saved %q, %v", files, err)
	}
	if data, err := os.ReadFile(files[0]); err != nil || string(data) != "12345678" {
		t.Errorf("saved %q, %v", data, err)
	}
	ph.request(IrpCreate, 0, nil)
	if status, _ := ph.request(IrpWrite, 2, writeReq(0, []byte("87654321"))); status != StatusSuccess {
		t.Errorf("after the closes: status %#x", status)
	}
}

// TestPrinterIPPTimeout checks that an IPP server that does not answer
// cannot hold up a job's close past the IPP timeout.
func TestPrinterIPPTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	ph := newPrinterHarness(t, "", srv.URL)
	ph.dev.ippTimeout = 100 * time.Millisecond
	ph.request(IrpCreate, 0, nil)
	ph.request(IrpWrite, 0, writeReq(0, []byte("doc")))
	done := make(chan uint32)
	go func() {
		ph.dev.HandleIRP(ph.h, &IORequest{DeviceID: 1, CompletionID: 9, MajorFn: IrpClose})
		done <- 0
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the close waited for the IPP server")
	}
}
