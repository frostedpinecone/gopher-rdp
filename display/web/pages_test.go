package web

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// failedPageWriter tracks whether the handler kept writing after failure.
type failedPageWriter struct {
	http.ResponseWriter
	writes int
	first  []byte
}

// Write rejects every chunk, recording the first attempted response.
func (w *failedPageWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		w.first = bytes.Clone(p)
	}
	return 0, io.ErrShortWrite
}

// TestViewerPageWriteErrors exercises the HTTP handlers without a network.
func TestViewerPageWriteErrors(t *testing.T) {
	var logs bytes.Buffer
	opts := rdp.DefaultOptions()
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	auto, _ := NewAutoWebHandler(opts, nil)
	single := NewWebHandler(nil, opts.Logger, 800, 600, rdp.KeyboardScancode)
	monitors := []MonitorRect{{Width: 800, Height: 600, Primary: true}, {Index: 1}}
	d := NewDispatcher(opts, monitors, opts.Logger, rdp.KeyboardScancode, nil)
	t.Cleanup(d.Close)
	multi := NewMultiMonitorHandler(d)
	tests := []struct {
		name    string
		handler http.Handler
		path    string
		marker  string
	}{
		{"single", single, "/?w=800", "<title>gopher-rdp</title>"},
		{"auto", auto, "/?kb=scancode", "<title>gopher-rdp</title>"},
		{"monitor", multi, "/?monitor=1", "<title>gopher-rdp</title>"},
		{"landing", multi, "/", "Display 1 &mdash; auto-detect"},
		{"disconnect", multi, "/disconnect", "<body>Disconnected</body>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok := httptest.NewRecorder()
			tt.handler.ServeHTTP(ok, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil))
			if ok.Code != http.StatusOK || !strings.Contains(ok.Body.String(), tt.marker) ||
				!strings.HasSuffix(strings.TrimSpace(ok.Body.String()), "</html>") {
				t.Fatalf("expected complete page containing %q, got status %d and %d bytes", tt.marker, ok.Code, ok.Body.Len())
			}
			logs.Reset()
			bad := &failedPageWriter{ResponseWriter: httptest.NewRecorder()}
			tt.handler.ServeHTTP(bad, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil))
			if bad.writes != 1 || len(bad.first) == 0 || !bytes.HasPrefix(ok.Body.Bytes(), bad.first) {
				t.Fatalf("expected one attempt to write page, got %d writes and %d initial bytes", bad.writes, len(bad.first))
			}
			if !strings.Contains(logs.String(), "page write failed") || !strings.Contains(logs.String(), io.ErrShortWrite.Error()) {
				t.Fatalf("missing page write failure, got %q", logs.String())
			}
		})
	}
}
