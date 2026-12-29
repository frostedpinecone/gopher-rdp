//go:build linux

package web

import (
	"encoding/json"
	"testing"
)

// checkCapture runs the real page with synthetic media devices. Drive the
// socket's message handler and keep the real socket for close events.
func checkCapture(t *testing.T, script string) {
	t.Helper()
	p := openBrowser(t, "--disable-background-networking", "--disable-component-update")
	v := serveViewerPage(t)
	p.call("Page.enable", nil)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
		const requests = [], sent = [], errors = [];
		let socket;
		addEventListener("error", e => errors.push(e.message));
		addEventListener("unhandledrejection", e => errors.push(String(e.reason)));
		Object.defineProperty(navigator, "mediaDevices", {value: {
			getUserMedia: opts => new Promise(resolve => {
				const track = {stops: 0, stop() { this.stops++; }, getSettings: () => ({width: 320, height: 240})};
				requests.push({opts, track, grant: () => resolve({getTracks: () => [track], getVideoTracks: () => [track]})});
			})
		}});
		window.WebSocket = class extends WebSocket {
			constructor(...args) { super(...args); socket = this; }
			send(data) { sent.push(Array.from(new Uint8Array(data))); super.send(data); }
		};
	`})
	openViewer(t, p, v, "scancode")
	raw := p.call("Runtime.evaluate", map[string]any{
		"awaitPromise": true, "returnByValue": true,
		"expression": `(async () => {
			function check(ok, label) { if (!ok) throw Error(label); }
			function receive(data) {
				socket.dispatchEvent(new MessageEvent("message", {data: new Uint8Array(data).buffer}));
			}
			const settle = () => new Promise(resolve => setTimeout(resolve, 0));
			async function grant(i) { requests[i].grant(); await settle(); }
			async function hangUp() {
				const closed = new Promise(resolve => socket.addEventListener("close", resolve, {once: true}));
				socket.close();
				await closed;
			}
			check(sent[0][0] === 13 && socket.readyState === WebSocket.OPEN, "viewer did not open");
			` + script + `
			await settle();
			check(!errors.length, "page errors: " + errors);
			return true;
		})()`,
	})
	var reply struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails *struct {
			Exception struct{ Description string }
		}
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.ExceptionDetails != nil {
		t.Fatal(reply.ExceptionDetails.Exception.Description)
	}
	if string(reply.Result.Value) != "true" {
		t.Fatalf("capture check returned %s", raw)
	}
}

// cameraDevices keeps frame delivery and encoder errors under test control.
const cameraDevices = `
	const start = () => receive([11,1,64,1,240,0,30,0]), stop = () => receive([11,2]);
	const readers = [], encoders = [], frames = [];
	const videos = () => sent.filter(m => m[0] === 12);
	window.VideoFrame = class {
		constructor() { this.closed = 0; frames.push(this); }
		close() { this.closed++; }
	};
	window.VideoEncoder = class {
		constructor(callbacks) { this.callbacks = callbacks; this.count = 0; encoders.push(this); }
		configure() { this.state = "configured"; }
		close() { this.state = "closed"; }
		encode() {
			this.count++;
			this.callbacks.output({byteLength: 1, copyTo: dst => dst[0] = 45});
		}
	};
	window.MediaStreamTrackProcessor = class {
		constructor() {
			const reader = {
				cancelled: 0,
				read() { return new Promise((resolve, reject) => { this.deliver = resolve; this.fail = reject; }); },
				async cancel() { this.cancelled++; }
			};
			this.readable = {getReader: () => reader};
			readers.push(reader);
		}
	};
	async function streaming() {
		start();
		await grant(0);
		check(requests[0].opts.video && readers[0].deliver, "camera reader missing");
		readers[0].deliver({value: new VideoFrame()});
		await settle();
		check(videos().length === 1 && videos()[0][1] === 45 && frames[0].closed === 1, "first frame missing");
	}
	function released(i) {
		check(requests[i].track.stops === 1 && readers[i].cancelled === 1 &&
			encoders[i].state === "closed", "camera still active after " + reason);
	}
`

// TestPageCamera stops a working stream, then completes operations from
// the previous capture after replacement. Before the fix Chromium reported
// "camera still active after socket close" and "old frame reached replacement".
func TestPageCamera(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"socket close", `await streaming(); await hangUp(); released(0);`},
		{"connection loss", `await streaming(); receive([14,1]); released(0);`},
		{"reader end", `
			await streaming();
			readers[0].deliver({done: true});
			await settle();
			released(0);
		`},
		{"encoder error", `
			await streaming();
			encoders[0].state = "closed";
			encoders[0].callbacks.error(Error("camera encoder failed"));
			released(0);
		`},
		{"reader error", `
			await streaming();
			readers[0].fail(Error("camera read failed"));
			await settle();
			released(0);
		`},
		{"encode throws", `
			await streaming();
			encoders[0].encode = () => { throw Error("encoding failed"); };
			readers[0].deliver({value: new VideoFrame()});
			await settle();
			check(frames[1].closed === 1, "failed frame leaked");
			released(0);
		`},
		{"late permission", `
			start(); stop(); start();
			await grant(1);
			check(encoders[0].state === "configured", "replacement encoder missing");
			await grant(0);
			check(requests[0].track.stops === 1 && encoders.length === 1, "late permission started an encoder");
			readers[0].deliver({value: new VideoFrame()});
			await settle();
			check(videos().length === 1 && !requests[1].track.stops, "new camera interrupted");
			stop();
			check(requests[1].track.stops === 1 && encoders[0].state === "closed", "new camera leaked");
		`},
		{"stale callbacks", `
			await streaming();
			stop(); stop(); released(0);
			start(); await grant(1);
			readers[0].deliver({value: new VideoFrame()});
			encoders[0].callbacks.output({byteLength: 1, copyTo() {}});
			encoders[0].callbacks.error(Error("old encoder"));
			await settle();
			check(videos().length === 1 && frames[1].closed === 1 && encoders[1].count === 0, "old frame reached replacement");
			readers[1].deliver({value: new VideoFrame()});
			await settle();
			check(videos().length === 2, "replacement stopped");
			stop(); released(1);
		`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCapture(t, cameraDevices+`const reason = "`+tc.name+`";`+tc.script)
		})
	}
}

// TestPageCameraVideo exercises video callbacks and the interval fallback
// without asking the browser for a real track or using a wall-clock delay.
// Both paths previously failed with "fallback still active".
func TestPageCameraVideo(t *testing.T) {
	for _, mode := range []string{"callback", "interval"} {
		t.Run(mode, func(t *testing.T) {
			checkCapture(t, cameraDevices+`
				window.MediaStreamTrackProcessor = undefined;
				const reason = "`+mode+`", players = [], ticks = new Map();
				let next = 0;
				function schedule(f) { ticks.set(++next, f); return next; }
				const cancel = id => ticks.delete(id);
				const element = document.createElement.bind(document);
				document.createElement = tag => {
					if (tag === "canvas") return {getContext: () => ({drawImage() {}})};
					if (tag !== "video") return element(tag);
					const player = {async play() {}, pause() { this.paused = true; }};
					players.push(player);
					if (reason === "callback") {
						player.requestVideoFrameCallback = schedule;
						player.cancelVideoFrameCallback = cancel;
					}
					return player;
				};
				window.setInterval = schedule;
				window.clearInterval = cancel;
				function tick() {
					const [id, run] = ticks.entries().next().value;
					if (reason === "callback") cancel(id);
					run();
				}
				start(); await grant(0);
				tick();
				check(videos().length > 0 && players[0].srcObject, "video did not start");
				const obsolete = ticks.values().next().value;
				stop();
				check(!ticks.size && !players[0].srcObject && requests[0].track.stops === 1, "fallback still active");
				start(); await grant(1);
				obsolete();
				check(!encoders[1].count && ticks.size === 1, "obsolete timer used the new encoder");
				tick();
				check(encoders[1].count === 1, "replacement video did not start");
				await hangUp();
				check(!ticks.size && !players[1].srcObject && requests[1].track.stops === 1, "video survived close");
			`)
		})
	}
}
