package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestSessionToken checks viewer access across routes and origins.
func TestSessionToken(t *testing.T) {
	for _, path := range []string{"/", "/ws", "/ws/control", "/disconnect", "/monitor/0"} {
		for _, tc := range []struct {
			token, origin string
			allowed       bool
		}{
			{"", "", false},
			{"wrong", "", false},
			{"secret", "https://attacker.invalid", false},
			{"secret", "http://localhost:8081", false},
			{"secret", "null", false},
			{"secret", "http://localhost:8080", true},
			{"secret", "", true},
		} {
			t.Run(path+"/"+tc.token+"/"+tc.origin, func(t *testing.T) {
				called := false
				h := WithSessionToken(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), "secret")
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:8080"+path+"?token="+tc.token, nil)
				r.Header.Set("Origin", tc.origin)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if called != tc.allowed {
					t.Fatalf("handler called=%v, want %v", called, tc.allowed)
				}
				if !tc.allowed && w.Code != http.StatusForbidden {
					t.Fatalf("status=%d", w.Code)
				}
				if w.Header().Get("Referrer-Policy") != "no-referrer" {
					t.Fatal("missing referrer protection")
				}
			})
		}
	}
}

// TestViewerTokenRedirects checks tokens in redirects and monitor links.
func TestViewerTokenRedirects(t *testing.T) {
	opts := rdp.DefaultOptions()
	auto, _ := NewAutoWebHandler(opts, nil)
	d := NewDispatcher(opts, []MonitorRect{{Index: 0, Width: 640, Height: 480, Primary: true}}, slog.New(slog.DiscardHandler), rdp.KeyboardScancode, nil)
	defer d.Close()
	multi := NewMultiMonitorHandler(d)
	for _, tc := range []struct {
		handler http.Handler
		path    string
	}{
		{NewWebHandler(nil, nil, 640, 480, rdp.KeyboardScancode), "/"},
		{auto, "/"},
		{multi, "/monitor/0"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path+"?token=secret", nil)
		WithSessionToken(tc.handler, "secret").ServeHTTP(w, req)
		if w.Code != http.StatusFound {
			t.Fatalf("status=%d", w.Code)
		}
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || u.Query().Get("token") != "secret" {
			t.Fatalf("token lost in redirect: %s", w.Header().Get("Location"))
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?token=secret", nil)
	WithSessionToken(multi, "secret").ServeHTTP(w, req)
	for _, link := range []string{"/monitor/0?token=secret", `<form class="buttons" action="/disconnect"><input type="hidden" name="token" value="secret">`, "/ws/control?token="} {
		if !strings.Contains(w.Body.String(), link) {
			t.Fatalf("missing token in %s", link)
		}
	}
}

// TestWebSocketRejectsForeignOrigin checks the upgrade response.
func TestWebSocketRejectsForeignOrigin(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:8080/ws", nil)
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	r.Header.Set("Origin", "https://attacker.invalid")
	w := httptest.NewRecorder()
	if _, err := upgradeWebSocket(w, r); err == nil || w.Code != http.StatusForbidden {
		t.Fatalf("foreign origin accepted: status=%d, err=%v", w.Code, err)
	}
}

// TestTokenWebSocketUpgrade checks a valid token on a real connection.
func TestTokenWebSocketUpgrade(t *testing.T) {
	srv := httptest.NewServer(WithSessionToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgradeWebSocket(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}), "secret"))
	defer srv.Close()
	conn := dialWebSocket(t, srv.URL, "/ws?token=secret")
	conn.Close()
}

// TestListenAddrLoopback checks the default viewer bind address.
func TestListenAddrLoopback(t *testing.T) {
	if got := ListenAddr("8080"); got != "127.0.0.1:8080" {
		t.Fatalf("listen address=%q", got)
	}
}
