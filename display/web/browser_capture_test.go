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

// microphoneDevices holds worklet loads and sample delivery until the
// test chooses to finish them, even after the socket has closed.
const microphoneDevices = `
	const start = () => receive([7,1,0,128,187,0,0,16,0,10,0]), stop = () => receive([7,0,0,0,0,0,0,0,0,0,0]);
	const active = () => getComputedStyle(document.getElementById("mic-indicator")).display !== "none";
	const contexts = [], modules = new Set(), samples = new Float32Array(480).fill(0.5);
	const packets = () => sent.filter(m => m[0] === 7);
	const node = () => ({connect() {}, disconnect() { this.detached = true; }});
	let worklet = false;
	URL.createObjectURL = blob => { modules.add(blob); return blob; };
	URL.revokeObjectURL = url => modules.delete(url);
	window.AudioContext = class {
		constructor() {
			this.sampleRate = 48000;
			this.processors = [];
			contexts.push(this);
			if (worklet) this.audioWorklet = {addModule: () => new Promise((ok, fail) => {
				this.loaded = ok;
				this.failed = fail;
			})};
		}
		createMediaStreamSource() { this.source = node(); return this.source; }
		createScriptProcessor() { const n = node(); this.processors.push(n); return n; }
		async close() { this.closed = true; }
	};
	window.AudioWorkletNode = class {
		constructor(ctx) {
			const n = node();
			n.port = {close() { this.closed = true; }};
			ctx.processors.push(n);
			return n;
		}
	};
	function scriptSample(proc, data = samples) {
		proc({inputBuffer: {numberOfChannels: 1, getChannelData: () => data}});
	}
	function released(i) {
		const ctx = contexts[i];
		check(requests[i].track.stops === 1 && ctx.closed && ctx.source.detached &&
			ctx.processors.every(p => p.detached && (!p.port || p.port.closed)), "microphone still in use");
	}
`

// TestPageMicrophone exercises both browser audio paths. Chromium used to
// report "late microphone started" and "old samples sent on replacement".
func TestPageMicrophone(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"late permission", `
			start(); stop(); await grant(0);
			check(requests[0].opts.audio && requests[0].track.stops === 1 && !active() &&
				!contexts.length, "late microphone started");
		`},
		{"socket close", `
			start(); await hangUp(); await grant(0);
			check(requests[0].track.stops === 1 && !active(), "late microphone survived socket close");
		`},
		{"replacement", `
			start(); start(); await grant(1); await grant(0);
			check(active() && contexts.length === 1 && requests[0].track.stops === 1 &&
				!requests[1].track.stops, "old permission replaced the microphone");
			stop(); check(requests[1].track.stops === 1 && !active(), "replacement leaked");
		`},
		{"connection loss", `
			start(); await grant(0);
			check(active(), "microphone did not start");
			receive([14,1]); released(0);
			check(!active(), "indicator lit after connection loss");
		`},
		{"track ended", `
			start(); await grant(0);
			check(active(), "microphone did not start");
			requests[0].track.onended?.();
			released(0);
			check(!active(), "indicator lit after track ended");
		`},
		{"script samples", `
			start(); await grant(0);
			const old = contexts[0].processors[0].onaudioprocess;
			scriptSample(old, samples.subarray(0, 1));
			check(active() && !packets().length, "partial sample sent");
			scriptSample(old, new Float32Array(960));
			check(packets().length === 2 && packets()[0].length === 967 &&
				packets()[0][7] === 255 && packets()[0][8] === 63 && packets()[1][7] === 0, "chunking failed");
			start(); await grant(1); released(0);
			scriptSample(old);
			check(packets().length === 2, "old samples sent on replacement");
			scriptSample(contexts[1].processors[0].onaudioprocess);
			check(packets().length === 3 && packets()[2][7] === 255, "replacement sample missing");
			stop(); stop(); released(1);
		`},
		{"late worklet", `
			worklet = true;
			start(); await grant(0);
			check(modules.size === 1 && !active(), "worklet is not pending");
			start(); await grant(1); released(0);
			contexts[0].loaded(); await settle();
			check(!active() && !contexts[1].processors.length && modules.size === 1, "old worklet started");
			contexts[1].loaded(); await settle();
			const old = contexts[1].processors[0].port.onmessage;
			old({data: [samples]});
			check(active() && packets().length === 1 && !modules.size, "worklet did not start");
			stop(); released(1);
			start(); await grant(2);
			old({data: [samples]});
			check(packets().length === 1, "old worklet sent samples");
			await hangUp(); released(2);
			check(!modules.size, "worklet URL retained on close");
		`},
		{"worklet fallback", `
			worklet = true;
			start(); await grant(0);
			start(); await grant(1); released(0);
			contexts[0].failed(Error("obsolete")); await settle();
			check(!active() && !contexts[1].processors.length, "old worklet started fallback");
			contexts[1].failed(Error("unsupported")); await settle();
			scriptSample(contexts[1].processors[0].onaudioprocess);
			check(active() && packets().length === 1 && !modules.size, "fallback failed");
			await hangUp(); released(1);
		`},
		{"setup failure", `
			window.AudioContext.prototype.createScriptProcessor = () => { throw Error("unavailable"); };
			start(); await grant(0); released(0);
			check(!active(), "indicator lit after setup failure");
		`},
	} {
		t.Run(tc.name, func(t *testing.T) { checkCapture(t, microphoneDevices+tc.script) })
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
