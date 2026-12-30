# Embed the Go client

The module is `github.com/frostedpinecone/gopher-rdp`. Its root package
is `rdp`. Use the fork path throughout a consumer project so its callback
types come from the same module. The library handles RDP while your
application supplies display, input and any local integrations.

## Start offline

The [README example](../README.md#use-the-go-library) prints
`1600x900 at 32 bpp`. Run the package examples from the repository root.
Go runs examples with expected output and compiles the connection example
without dialing a server.

```bash
go test -count=1 -run '^Example' -v .
```

Read all exported types, methods and field comments for the revision you
have checked out.

```bash
go doc -all .
```

## Defaults

Start from `rdp.DefaultOptions()` and set `Host`. A zero-value `Options`
struct follows a different path through validation. In particular, zero
dimensions become 1024 × 768. `NewClient` validates and retains the
supplied options. To keep settings for Retry, use
`rdp.NewClient(opts.Clone())`. The [copy](../options.go) has independent
monitor and device settings and shares the logger and callbacks. Keep
the original for the viewer. The client updates the dimensions and
monitor layout in its own copy, even while `Connect` returns. Avoid
reading or copying live options. Read both dimensions together with
`FramebufferDims()` or register `OnResize` before connecting. A size of
`(0, 0)` means there is no framebuffer, for example during recovery.

`Options.Port` accepts 1 to 65535. The zero value means the caller
omitted the port and selects 3389. Validation returns an error for a
negative port or one above 65535. If your application accepts a port
from the user, reject an explicit zero before setting `Options.Port`.

| Setting | Library defaults | CLI defaults |
| --- | --- | --- |
| Port and initial display | 3389, 1600 × 900, 32 bpp | Same starting values, viewer size may override |
| Clipboard | Enabled | Enabled unless disabled by profile or flag |
| Audio input and output | Off | Off |
| Graphics pipeline (`GFX`) | Off | On |
| Wallpaper, full window dragging, menu animation, composition | Off | On |
| Theming, cursor effects and font smoothing | On | On |
| Heartbeat | 10 seconds | 10 seconds |
| Automatic reconnect | Off | On, 10 attempts per lost connection |
| Desktop viewer keyboard grab (`GrabKeyboard`, Linux) | Off | On |

See [Options and validation](../options.go) for all settings, including
monitor topology, logging, scaling and device descriptors.

The heartbeat ends a connection that has been silent for the timeout. On
Linux it first asks TCP whether the server's computer still acknowledges
the client's data, and then keeps the connection, since some servers send
nothing while the screen stands still. So it does not notice a server that
hangs on a running computer. Nor does it notice a loss behind a tunnel or
proxy, such as an SSH port forward, which acknowledges the data itself. On
other systems silence alone ends the connection. A
`HeartbeatTimeout` of 0 turns the heartbeat off. `NewClient` refuses
a negative one and one under two nanoseconds, whose half, the
keep-alive interval, would be zero.

Before the heartbeat gives a connection up, `OnStall` tells that it
stopped answering. On Linux the callback gets `true` once the server's
computer has left the client's data unacknowledged for two seconds, or
for a quarter of a `HeartbeatTimeout` under eight seconds, and `false`
when it answers again or the connection ends. `Stalled` returns the
last report. A loss shows only while the client has something to send:
right after its limit while it sends input, and after the next
keep-alive, up to half the heartbeat timeout later, while it is idle.
When the network returns, TCP sends again only as its retry timer runs
out, which doubles with each try, so the end of a stall can trail the
network by seconds. The callback has the heartbeat's blind spots: a
server that hangs on a running computer, and a tunnel or proxy. It never
fires on other systems or with the heartbeat off. Return from it
promptly, since a reconnect waits for it.

After setup, each outgoing packet has a 30-second write deadline,
even with the heartbeat off or while frames keep arriving. A large
channel message gets a fresh deadline for each chunk. A timeout,
short write or other write failure ends that connection and follows
the usual [reconnection policy](#when-recovery-stops). The client never
resends part of a packet. Calling `Close` from another goroutine
interrupts an active write without waiting for its deadline.

### Monitor layouts

`Options.Monitors` accepts up to `rdp.MaxMonitors` (16) entries. Mark
exactly one monitor as primary and place it at (0,0). Other monitors
can have negative coordinates. The client rounds each width down to
an even number. The [combined desktop](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/a8029f8e-01e1-4f19-af67-bcad5bdef624)
must then span 200 to 32,766 pixels on each axis, including any gaps.
Leave `Monitors` empty to use `Width` and `Height` for one display.

For multiple monitors the client checks the server's
[extended client data flag](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/b2975bdc-6d56-49ee-9c57-f2ff3a0b6817)
on every connection. If the flag is absent, `Connect` stops before
sending the layout. The error matches both `ErrNotSupported` and
`ErrMCSConnectFailed` with `errors.Is`. To try one screen, create a
new client with an empty `Monitors` list and the desired dimensions.

## Connect and receive events

Follow [ExampleClient_Connect](../example_test.go) for the call sequence.
It enables up to three reconnect attempts per loss and waits for final
shutdown. It uses a placeholder host and no credentials.

1. Choose how to verify the server and whether to require NLA. Read
   [connection policy](security.md#server-identity) before adding credentials.
2. Call `rdp.NewClient(opts)` and handle validation errors. Arrange to call
   `Close` when finished.
3. Register handlers before `Connect`. In particular, `OnH264Frame` affects
   capability negotiation: the client offers H.264 and hands you the encoded
   frames. To get decoded pixels instead, set `Options.NewH264Decoder`.
   The callback takes precedence over it, and `NoAVC` turns both off.
   Drawing callbacks can run before `Connect`
   returns: the server may draw before the Font Map that ends
   finalization. So can `OnResize`, when the server chose another
   desktop size. Do not hold a lock across `Connect` that these
   callbacks take. Keep callbacks brief and copy borrowed data before
   handing it to another goroutine.
4. Call `Connect` once per client. Opening the TCP
   connection and the TLS handshake each give up after 10 seconds, and
   the whole setup, up to the end of finalization, after a minute; each
   automatic reconnect gets a minute of its own. Running out of time ends
   the attempt with an error that matches `os.ErrDeadlineExceeded`, or
   `context.DeadlineExceeded` when the dial or TLS limit ran out. On
   success the client processes incoming data in the background. Use
   `State` for diagnostics.
5. Wait on `<-client.SessionDone()` to keep your application running
   through reconnects. Wait on `<-client.Done()` if you want to stop at
   the first lost connection.

### Connection and session lifetime

Calling `Connect` again during setup, an active session or recovery
returns `rdp.ErrAlreadyConnected` without dialing or changing the
session. This includes the wait between retries, even though `State()`
reports `StateDisconnected`. After shutdown, `Connect` returns
`net.ErrClosed`.

To cancel initial setup, call `Close()` or `CloseWithCause`. This
interrupts the dial or socket I/O. Wait for `Connect` to return before
reusing redirected devices. It releases the handlers it created, even
when a setup callback called `Close`.

You can keep the channel from `SessionDone()` for the whole session.
It stays open across retries and resizes that require a new connection.
Each attempt has its own `Done()` channel. Read it again after recovery
to watch the new connection.

1. When recovery starts, the client enters `StateDisconnected` and
   closes the old `Done()` before calling `OnReconnecting` once. The
   first attempt waits for that callback to return. The reader drops
   packets that finish reading after `Done()` closes, including during
   server reactivation. A callback already running can still finish.
2. The new reader can deliver updates as soon as the client reaches
   `StateConnected`. If it loses the connection before the client can
   announce success, the client can skip `OnReconnected`. If it drops
   during that callback, `Done()` closes immediately. The next
   `OnReconnecting` or `OnDisconnect` waits for the callback to return.
3. On final shutdown, the client enters `StateDisconnected` and closes
   `Done()` before `SessionDone()`. Cleanup and `OnDisconnect` can still
   be pending. After `SessionDone()` closes, `DisconnectCause()` returns
   the terminal error even if the callback has yet to run. Local closes
   and a failed initial `Connect` skip that callback. In both cases the
   cause is nil unless you supplied a local reason to `CloseWithCause`.
   The first close or terminal error determines the cause.

### When recovery stops

`AutoReconnect` applies after a connection has succeeded. A lost
connection or heartbeat timeout starts recovery. A dropped TLS
handshake can be retried. The following events stop recovery even
when the retry count is unlimited.

| Event | What the caller receives |
| --- | --- |
| The certificate verifier rejects the peer, including on a later handshake | `ErrTLSFailed` and the verifier's original error |
| The server avoids TLS although `RequireTLS` or a certificate verifier requires it | `ErrNegotiationFailed` |
| The server received [another security request](security.md) than the client sent | `ErrSecurityRequestChanged` and `ErrMCSConnectFailed` |
| The server rejects the credentials | `ErrAuthFailed` and the server's reason |
| NLA fails after sending credentials with `SingleAuthAttempt` enabled | `ErrAuthFailed` with the underlying failure |
| The replacement server lacks support for the saved [monitor layout](#monitor-layouts) | `ErrNotSupported` and `ErrMCSConnectFailed` |
| The server disconnects or logs off the session | `ErrDisconnected` with the server's reason |
| The server redirects the session | `ErrServerRedirect` and a `*RedirectError` with the target. The caller decides whether to connect there. |

An initial `Connect` returns the error directly and ends the session.
Create a new client to try again, even if the first dial failed.
During recovery `OnDisconnect` receives the error once. Use `errors.Is` for the
[error values](../errors.go) and `errors.As` for the redirect details
or the numeric `Reason` in a `*MCSDisconnectError`.
If transient failures exhaust a finite retry limit, the callback
receives `ErrReconnectFailed` together with the last attempt's error.

Each attempt waits before it dials: up to a second for the first, and
up to twice as long for each later one, at most 30 seconds. A random
part of each wait spreads out clients that lost the same server.
`OnReconnectAttempt` reports each attempt's number, the limit, the wait
and the error that led to it, before the wait starts. A
`MaxReconnectAttempts` of 0 retries without limit. Each recovery counts
its attempts from 1 again. `Validate` accepts negative limits, which
skip all retries.

Call `Close()` to stop automatic recovery, including from
`OnReconnecting` and `OnReconnectAttempt`. It cancels the retry delay or pending dial and closes
the socket if setup is already in progress. This also applies when a
resize requires a new connection. The worker finishes cleanup in the
background after any active callback returns. A canceled reconnect
triggers neither `OnReconnected` nor `OnDisconnect`. Repeated calls to
`Close()` are safe, also from the logger and from callbacks that closing
runs, such as a camera's stop callback, which can also read `Done()`.
Create a new client to connect again after closing.

## Work with a connected client

| Task | API and ownership |
| --- | --- |
| Render updates | `OnBeginPaint` and `OnEndPaint` delimit batches: an EGFX frame, the updates of one fast-path packet, or a slow-path update. A batch ends with the end callback set with its begin; `OnPaint` sets both at once, so a replacement from another goroutine never mixes an old and a new one. Inspect `BitmapUpdate.TopDown`, `IsCompressed` and `BitsPerPixel` before interpreting `Data`. |
| Render strided graphics | `OnStridedBitmap` borrows surface memory until the callback returns. Respect the byte stride. Keep `OnBitmap` for other paths. |
| Show the pointer | `OnPointer` reports hidden, default, shape or cached cursor updates. A new shape carries top-down RGBA pixels and a hotspot. When the session has already shown a pointer, `OnPointer` calls the new callback with it before returning, on the goroutine that called `OnPointer`; updates that arrive meanwhile follow that call. So guard what the callback changes against that goroutine as well, and expect the current pointer first if you set the callback again to wait for the next update. After a reconnect the callback gets the default pointer until the new connection's server shows another. |
| Send input | Handle the errors from the [keyboard, mouse and lock key methods](#send-input), especially during connection loss. |
| Change display layout | `Resize` requests one monitor and `ResizeMulti` requests a layout. Display control requests an even width and sides of 200 to 8192 pixels. The server chooses the active size. A request leaves the framebuffer and `Options.Width` and `Height` at that size until the server changes it. Register `OnResize` before `Connect` to receive the chosen size after the initial exchange as well as later changes. Use `RefreshRect` to request a redraw. |
| Play or capture sound | Handle `OnAudioData` and `OnAudioClose`. For input, use `OnAudioInputOpen`, `AudioInputFormat`, `SendAudioInput` and `OnAudioInputClose`. |
| Handle a custom dynamic channel | Register `OnDynChannel` before connecting. The client refuses duplicate live IDs before calling it. For channels you manage, use `OnOpen` for work that requires a successful Create Response. Setting callbacks on built-in channels replaces the client's callbacks. |

The client accepts one playback channel at a time. If the channel
closes, the server can open another one on the same connection.
Playback and recording require a complete format exchange. The client
skips PCM offers whose frame size or byte rate disagrees with the
channel count, sample width or rate.

`OnAudioInputOpen` runs after the client confirms the initial format
and again on a successful format change. Send samples in the format
passed to the callback. A failed change keeps the previous format.

Until the first nonempty call to `SendAudioInput`, the client sends
silence while you start capture or wait for permission. Empty calls
leave that timer running. For direct PCM, use the negotiated sample
width (unsigned for 8-bit). For ADPCM, supply 16-bit little-endian PCM.

`SendAudioInput` accepts chunks of any size. For direct PCM, the
client collects the number of frames the server requested in the
[Open PDU](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpeai/97db7244-249b-4a79-ad50-7e45e2f760a0).
For ADPCM, it encodes complete codec blocks. The client rejects
requests for zero frames or more than 1 MiB of input PCM per packet.
It discards any partial packet when recording ends or the server
successfully changes the format.

Stop the local microphone in `OnAudioInputClose`. It runs once per
active recording when the channel closes, the client shuts down or the
connection is lost. It can call `Close`. Wait for `OnAudioInputOpen`
before resuming capture after a reconnect. The client accepts one
microphone channel at a time.

### Send input

`OnReconnected` can run before the remote desktop accepts input.
[KRDP 6.8.4](compatibility.md#servers) starts its input a moment after
the connection: in a local test it lost a click sent the moment the
callback ran and took one sent five milliseconds later. A program that
sends input from `OnReconnected` itself should wait for the first new
frame, which came 54 to 72 ms after the callback. The
[reconnect test](../client_krdp_test.go) registers its frame callback
before the interruption and uses `Done()` to ignore old frames. Input
that a person makes arrives later than that, so both viewers accept it
again as soon as the callback runs.

`SendKeyboard` clears the extended-key flag. Use `SendKeyboardExtended`
for arrows, navigation keys, right-hand Ctrl and Alt, numpad Enter and
divide, Print Screen, the Windows keys and the context menu key.
`SendPause` sends the whole press and release in one slow-path packet,
even on a connection using fast-path input. `SendUnicode` takes one
UTF-16 unit. Send characters outside the Basic Multilingual Plane,
such as most emoji, as two surrogates.

Use `SendMouse` for ordinary buttons and movement. `SendMouseX` sends
the back and forward buttons, `pdu.PtrXFlagsButton1` and
`pdu.PtrXFlagsButton2` with `pdu.PtrXFlagsDown` for a press. Mouse
positions outside 0 to 65535 stop at the nearest edge.

`SendMouseWheel` takes whole clicks, positive up or right, at most
64 per call. Accumulate touchpad fractions until they make a click.
Windows can drop wheel events that arrive together, so the client sends
up to two clicks (240 units) per event and waits 10 ms between events.
This adds up to 310 ms of pacing, plus the time to write. Keep later
input behind the call. If the server lacks extended mouse buttons or
horizontal scrolling, the corresponding call returns `ErrNotSupported`
without sending anything. A server can also announce the buttons and
drop them, as [KRDP before 6.8.0](compatibility.md#servers) does.

Finalization sends a Synchronize with Caps Lock, Num Lock and Scroll
Lock off, including during server reactivation on the same connection.
Send the local states with `SendLockKeys` once connected, after
`OnReconnected` and when the window regains focus. Its Synchronize event
also releases every key and button on the server, so press the ones still
held again after it.

Input calls and `RefreshRect` return `ErrNotConnected` if the connection
ends while they wait for the writer. A wheel turn also stops if the
connection ends between events. Earlier clicks may already have reached
the server. Discard input still queued in the viewer on loss, since a
new call after recovery targets the new connection.

### Resize while display control starts

`ResizeMulti` checks the same [monitor count, primary position and
desktop bounds](#monitor-layouts) so the layout fits on reconnect.
Invalid requests leave any queued resize in place.

Only the latest valid request waits for the display channel's capabilities.
If the channel has yet to open, `Resize` waits until five seconds after
the current connection started, then reconnects to request the new
size. `ResizeMulti` reconnects immediately in that case. Each new
connection gets its own deadline.

The [server's offer](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpedisp/8989a211-984e-4ecc-80f3-60694fc4b476)
limits the monitor count and total pixels after sizing each monitor.
Check the error returned by either method. A nil error can mean the
request is queued. Register `OnResizeError` to handle a later refusal
or write failure when capabilities arrive. The callback runs on the
reader and can submit another size.

The client saves the layout after sending it or when reconnecting
to request it. A failed send leaves the last usable layout intact.
`ResizeMulti` stores the monitors in `Options.Monitors`. A successful
single-monitor request clears that list.

### Capture a frame

`FramebufferTopDown` returns a fresh RGBA copy and its dimensions. It
returns no pixels before a framebuffer exists. The framebuffer holds what
the server drew whether or not drawing callbacks are set, so a viewer
that sets them after `Connect` can start from it. To reuse storage, size a
buffer from `FramebufferDims` and call `FramebufferWriteTopDown`. A
zero-size result can mean a resize made the buffer too small.
`FramebufferWriteRectTopDown` copies one rectangle the same way, clipped
to the screen, and returns the part it copied. A viewer that keeps its own
picture can thus fetch only the area an update changed.

A viewer that joins a running session sets its drawing callbacks and then
calls `ReadFramebuffer`. It gets the screen between two updates, so no
update is lost or drawn twice around it. Do not call it from the client's
callbacks. H.264 that went to an `OnH264Frame` callback is not in the
framebuffer. After setting that callback to another receiver, or to nil,
call `RestartGraphics`: the server then sends the whole picture again, and
H.264 begins with a key picture. FreeRDP's shadow server cannot begin it
anew, so with it the new receiver gets no H.264. `ErrNoRestart` from the
[egfx package](../protocol/egfx/restart.go) means that the server's version
of the graphics protocol is too old to start over.

For a diagnostic image, `DumpFramebuffer` writes a PPM file in the
current directory. A later dump at the same size overwrites the previous
file. Use a private working directory and check the returned error.

For PNG output, call this function from the application after the first
paint. The caller chooses a private destination and owns the writer.

```go
package capture

import (
	"errors"
	"image"
	"image/png"
	"io"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// WritePNG copies one frame and encodes it without changing the client.
func WritePNG(dst io.Writer, client *rdp.Client) error {
	pixels, width, height := client.FramebufferTopDown()
	if len(pixels) == 0 {
		return errors.New("no frame available")
	}
	frame := &image.RGBA{
		Pix:    pixels,
		Stride: 4 * width,
		Rect:   image.Rect(0, 0, width, height),
	}
	return png.Encode(dst, frame)
}
```

### Measure a session

[Client.Stats](../stats.go) counts the received bytes by what they carried and
times each frame. The counters are always on. Subtract an earlier `Stats` for
the time between two calls:

```go
before := client.Stats()
time.Sleep(10 * time.Second)
now := client.Stats()
last := now.Since(&before)
fmt.Println(last.Received.Total(), last.Drawn.Count(), last.Drawn.Quantile(0.95))
```

`Received` can lag by one slow-path packet. See [CLI statistics](cli.md#statistics)
for how the counters handle disconnects and messages split across packets.

`Drawn` ends when your drawing callbacks return. For the time until a frame is
on the screen, turn on `TimeShownFrames`. A viewer of your own then takes
`FrameStart` in its `OnEndPaint` callback and passes it to `FrameShown` once
it shows the frame. The web viewer and the single-window desktop viewer
do this already. The multi-window desktop viewer does not report `Shown`.

`Input` times each successful input PDU write, including the wait for
another writer and the Synchronize sent during finalization. Pause
counts once. A wheel turn can contribute several samples, excluding
the pauses between them.

### Exchange clipboard data

Enable clipboard sharing only with consent. `OnClipboardUpdate` reports
the available formats. When the session reports a copy before you set
the callback, as it can for a copy made before you connected, the
callback gets it when you set it, unless you have offered local data
since; set `OnClipboardText` and `OnClipboardImage` first. After a user
requests a paste, use
`RequestClipboard` or `RequestClipboardImage`. The response arrives later
via `OnClipboardText` or `OnClipboardImage` (PNG). To offer data to the
remote session, use `SetClipboard` or `SetClipboardImage`, or
`SetClipboardData` for the text and image of one local copy together.
Each call replaces what was offered before, so text and an image set by
separate calls are not offered together. Before sending the paste
keystroke, call `WaitClipboardAck` with a short timeout and handle its
error. It waits for replies to format lists already sent. It can return
`nil` before the channel is ready to send the offer or after the server
rejects it. Even after an acknowledgement,
[Windows can paste an earlier copy](compatibility.md#servers).

The client offers the data when its clipboard channel becomes ready,
and again after an automatic reconnect, until something is copied in
the remote session. `SetClipboardEnabled` also outlasts a reconnect.

A remote copy can offer text and an image together. A local clipboard
written with one and then the other keeps only the second, so request the
format you will place; the viewers request the text.

When you request both formats, the client waits for the first reply before
sending the second request. It keeps one queued request per format. A
queued call returns immediately and the client logs any later send error.
Turning sharing off clears the queue and discards the outstanding reply.
So does offering local data, whose copy is newer than the remote data on
its way. When the server restarts its clipboard process, as Windows does
after a lock screen or a UAC prompt, the client forgets the request in
flight and the queue. A request the server leaves unanswered for 30
seconds goes with a warning, and the queue with it: a reply names no
format, so a later one could not be told from the next request's.

The [clipboard handler](../protocol/cliprdr/encoding.go) checks the PNG
dimensions before decoding pixels. The outgoing bitmap must fit in 64 MiB,
including the headers. Each pixel takes four bytes, regardless of the
compressed PNG size. An incoming 32-bit bitmap keeps its fourth byte as
alpha only when its header declares an alpha mask or some pixel's
fourth byte is set; otherwise that byte is unused and the PNG is opaque.
Received text ends at its first NUL, and a reply that answers no request
is dropped.

Register the following callbacks before connecting. This example reports
availability and size only. It leaves the request for content to the
user's paste action.

```go
package clipboard

import (
	"fmt"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// Observe reports clipboard changes without logging the content.
func Observe(client *rdp.Client) {
	client.OnClipboardUpdate(func(text, image bool) {
		fmt.Printf("Available formats (text=%t, image=%t)\n", text, image)
	})
	client.OnClipboardText(func(text string) {
		fmt.Printf("Received %d bytes of text\n", len(text))
	})
}
```

## Handle failures

Use `errors.Is` with the [sentinel errors](../errors.go) to keep error
handling independent of the surrounding message. For example, distinguish
`ErrNoHost` during validation, `ErrConnectionFailed` during dialing,
`ErrAuthFailed` during sign-in and `ErrHeartbeatTimeout` after connection.
Retain the wrapped error for private diagnostics.

## Resources

- [Client implementation](../client.go) and [callbacks](../callbacks.go)
- [Go documentation comments](https://go.dev/doc/comment)
- [Testable examples in Go](https://go.dev/blog/examples)
- [Managing Go dependencies](https://go.dev/doc/modules/managing-dependencies)
