//go:build linux

package web

import (
	"slices"
	"testing"
	"time"

	"github.com/frostedpinecone/gopher-rdp/internal/rdptest"
)

// openConnectingTab records real writes to the viewer while RDP setup
// or recovery is paused. Opening the WebSocket alone must not enable
// keyboard and mouse input.
func openConnectingTab(t *testing.T, url string) *browserPage {
	t.Helper()
	page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	page.call("Page.enable", nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		window.inputTypes = [];
		window.WebSocket = class extends WebSocket {
			constructor(...args) {
				super(...args);
				window.viewerSocket = this;
				this.addEventListener("message", e => {
					const b = new Uint8Array(e.data);
					if (b[0] === 14 && b[1] === 0) window.recovered = true;
				});
			}
			send(data) {
				super.send(data);
				const type = new Uint8Array(data)[0];
				if ([1, 2, 8, 10].includes(type)) inputTypes.push(type);
			}
		};`})
	page.call("Page.navigate", map[string]any{"url": url + "/?monitor=0&w=320&h=240&kb=scancode&nodpr=1"})
	waitFor(t, page, "window.viewerSocket.readyState === WebSocket.OPEN")
	page.keys("down KeyA a 65", "up KeyA a 65")
	page.pointer("mousePressed", 40, 30, "back", 8)
	page.pointer("mouseReleased", 40, 30, "back", 0)
	return page
}

// checkFirstInput reads through a fresh pointer move on the session.
// The only input messages must be a lock sync, the C tap and that move.
func checkFirstInput(t *testing.T, page *browserPage, session *rdptest.Session) {
	t.Helper()
	waitFor(t, page, `document.getElementById("overlay").classList.contains("hidden")`)
	page.keys("down KeyC c 67", "up KeyC c 67")
	page.mouse("mouseMoved", 120, 110, false)
	if err := session.Raw.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var keys []uint16
	for !slices.Contains(keys, 0x2e) {
		packet, err := rdptest.ReadTPKT(session.TLS)
		if err != nil {
			t.Fatalf("waiting for C after key presses %x: %v", keys, err)
		}
		if typ, body, ok := shareData(packet); ok && typ == 28 {
			keys = append(keys, keyPresses(body)...)
		}
	}
	if !slices.Equal(keys, []uint16{0x2e}) {
		t.Errorf("desktop received key presses %x, want only C", keys)
	}
	if x, y := clientUntilMouse(t, session); x != 120 || y != 110 {
		t.Errorf("first mouse event reached the desktop at (%d,%d), want (120,110)", x, y)
	}
	var sent []int
	page.eval("window.inputTypes", &sent)
	if !slices.Equal(sent, []int{8, 1, 1, 2}) {
		t.Errorf("browser sent input types %v, want only lock sync, C down, C up and move", sent)
	}
}

// TestPageMonitorConnecting holds back the Font Map while a tab of the
// multi-monitor viewer has its socket open. Input during that time must
// not wait on the socket and reach the desktop once it opens.
func TestPageMonitorConnecting(t *testing.T) {
	ln, opts := listenForDesktop(t)
	url, _, _ := serveViewer(t, opts, 2)
	page := openConnectingTab(t, url)
	raw, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	server := rdptest.Handshake(t, raw)
	writeServer(t, server, rdptest.FontMap())
	session := &rdptest.Session{TLS: server, Raw: raw}
	tabReady(t, session)
	checkFirstInput(t, page, session)
}

// TestPageAttachDuringReconnect replaces a tab after the viewer has
// reported the loss to the old one, while a connection is unanswered.
func TestPageAttachDuringReconnect(t *testing.T) {
	for name, monitors := range viewerKinds {
		t.Run(name, func(t *testing.T) {
			srv := rdptest.Listen(t)
			proxy := rdptest.NewProxy(t, srv)
			url, _, _ := serveViewer(t, proxyOptions(srv, proxy), monitors)
			old := openMonitor(t, url, 0)
			first := srv.Next(t, 10*time.Second)
			tabReady(t, first)
			proxy.Set(rdptest.ProxyHold)
			if err := first.Raw.Close(); err != nil {
				t.Fatal(err)
			}
			if got := nextStatus(t, old); got != statusReconnecting {
				t.Fatalf("status at loss %d, want reconnecting", got)
			}
			select {
			case <-proxy.Lost:
			case <-time.After(5 * time.Second):
				t.Fatal("no attempt reached the proxy")
			}
			page := openConnectingTab(t, url)
			proxy.HangUp()
			proxy.Set(rdptest.ProxyForward)
			second := srv.Next(t, 10*time.Second)
			waitFor(t, page, "window.recovered === true")
			checkFirstInput(t, page, second)
		})
	}
}

// TestPageLateAttachment lets the status change while the initial
// snapshot is still on its way. The newer dialog must keep the focus
// and its button even after a message following the stale snapshot.
func TestPageLateAttachment(t *testing.T) {
	for _, tc := range []struct {
		button string
		first  []byte
	}{
		{"cancel", jsonMessage(attemptStatus{Number: 1, Delay: 60000}, wsMsgStatus, statusAttempt)},
		{"retry", endStatus{Title: "Disconnected", Reason: lostForGood, Retry: true}.message()},
	} {
		t.Run(tc.button, func(t *testing.T) {
			page := openBrowser(t, "--disable-background-networking", "--disable-component-update")
			v := servePageWithStatus(t, tc.first)
			page.call("Page.navigate", map[string]any{"url": v.url + "/?w=320&h=240&kb=scancode"})
			v.next(t, 0x0d)
			shown := `document.activeElement.id === "dialog" && document.getElementById("overlay-` + tc.button + `").offsetWidth > 0`
			waitFor(t, page, shown)
			v.out <- []byte{wsMsgAttached, statusConnected}
			v.out <- []byte{wsMsgResize, 0x41, 1, 0xf0, 0}
			waitFor(t, page, `document.getElementById("screen").width === 321`)
			var stayed bool
			if page.eval(shown, &stayed); !stayed {
				t.Fatal("late attachment dismissed the active dialog")
			}
		})
	}
}
