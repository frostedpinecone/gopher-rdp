package web

import (
	"bytes"
	_ "embed"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
)

// dialogCSS is the style that every page shares.
//
//go:embed dialog.css
var dialogCSS []byte

// viewerPage is the viewer without the shared style.
//
//go:embed index.html
var viewerPage []byte

// indexHTML is the viewer shared by all display modes: viewerPage with
// dialogCSS in place of the comment that names it.
var indexHTML = bytes.Replace(viewerPage, []byte("/* dialog.css */"), dialogCSS, 1)

// writePage sends a complete HTML response and reports failed writes.
func writePage(w http.ResponseWriter, log *slog.Logger, page string, data []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(data); err != nil {
		log.Warn("page write failed", "page", page, "error", err)
	}
}

// dialogPage returns a page that shows one dialog. class says how the
// dialog is marked, as in dialog.css, and body is its HTML.
func dialogPage(title, class string, body []byte) []byte {
	page := fmt.Appendf(nil, `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>%s</title>
<style>
%s
body { min-height: 100vh; background: var(--background); }
</style></head>
<body class="backdrop"><main class="dialog %s">
`, title, dialogCSS, class)
	return append(append(page, body...), "</main></body></html>\n"...)
}

// monitorPage lists the current monitor sizes, including unresolved ones.
func monitorPage(monitors []MonitorRect, token string) []byte {
	body := []byte("<h1>Displays</h1>\n<p>Open each display in its own tab, then move the tab to the screen you want.</p>\n<ul>\n")
	for _, m := range monitors {
		res := fmt.Sprintf("%dx%d", m.Width, m.Height)
		if m.Width == 0 {
			res = "auto-detect"
		}
		label := fmt.Sprintf("Display %d &mdash; %s", m.Index, res)
		if m.Primary {
			label += " (primary)"
		}
		body = fmt.Appendf(body, "<li><a href=\"/monitor/%d?token=%s\" target=\"_blank\">%s</a></li>\n", m.Index, url.QueryEscape(token), label)
	}
	body = fmt.Appendf(body, `</ul>
<p class="detail">Keep this page open. Closing it ends the session.</p>
<form class="buttons" action="/disconnect"><input type="hidden" name="token" value="%s"><button>Disconnect</button></form>
<script>
var proto=location.protocol==="https:"?"wss:":"ws:";
var ws=new WebSocket(proto+"//"+location.host+"/ws/control?token="+encodeURIComponent(new URLSearchParams(location.search).get("token")||""));
ws.onclose=function(){window.close();};
</script>
`, html.EscapeString(token))
	return dialogPage("gopher-rdp (multi monitor)", "plain", body)
}

// disconnectPage says that the user ended the session.
func disconnectPage() []byte {
	return dialogPage("gopher-rdp", "closed", []byte("<h1>Disconnected</h1>\n<p>The session ended.</p>\n"))
}
