# How a session works

The same [Go client](../client.go) drives the native viewer, the web
viewer and headless applications. A viewer chooses a display size, supplies
callbacks and translates local input into client calls.

```text
     desktop windows          browser tabs       headless application
            |                      |                       |
       display/gui            display/web                  |
            |                      |                       |
            +----------------------+-----------------------+
                                   |
                      rdp.Client and rdp.Options
                                   |
               graphics, input, licensing, virtual channels
                                   |
                     MCS / GCC and session security
                                   |
                         X.224 / TPKT over TCP
                                   |
                               RDP server
```

## From startup to a desktop

1. [The command](../client/main.go) loads one profile, applies command-line
   options and selects a viewer. A library caller can start at `NewClient`.
2. GUI and headless clients establish the RDP connection directly. A
   single-window GUI client without a host or password first opens the
   [connection form](../display/gui/launcher.go) and connects when the
   user submits it. The session then takes over the same window. The
   [web handler](../display/web/web.go) first serves the embedded page.
   For a single display, the [CLI viewer](../display/web/viewer.go)
   uses the viewport size in the first `/ws` request to start RDP
   before it completes the WebSocket upgrade.
3. `Connect` establishes TCP and [negotiates the transport and security
   path](../connect.go), [joins channels](../mcs.go), sends the
   [Client Info](../security.go), completes [licensing](../licensing.go)
   and [exchanges capabilities](../activation.go). See
   [protocol coverage](protocols.md) for the relevant packages. The
   [channel setup](../channels.go) attaches a handler to each static
   channel and to each dynamic channel the server opens.
4. The [receive loop](../receive.go) dispatches screen updates
   ([bitmaps](../bitmap.go), [drawing orders](../orders.go),
   [surface commands](../surface.go) and [pointers](../pointer.go)),
   input-related events and [virtual channel](../vchannel.go) traffic.
   Each redirected drive answers its requests on a
   [goroutine of its own](../protocol/rdpdr/queue.go), in order. A slow
   disk or network mount can still stall the reader when the next
   request has to wait for [queue space](device-redirection.md#share-a-folder).
   Closing the connection's `Done()` channel wakes that reader and
   stops the drive from starting any waiting request.
   The application's [callbacks](../callbacks.go) determine how to present
   or forward them. [Input](../input.go) (using Fast-Path Input PDUs when
   the server advertises them, with slow-path fallback) and
   [display requests](../resize.go) travel back through the same client.
   The single-window desktop viewer sends input and resize calls through a
   bounded [background queue](../display/gui/input_queue.go) that coalesces
   adjacent pointer moves and resizes so stalled writes do not freeze
   Ebitengine's UI loop.

## Graphics ownership

The [framebuffer](../framebuffer.go) stores bottom-up RGBA pixels. Callers
that need a stable copy can request a [top-down snapshot](../screen.go).
Legacy bitmap updates can be compressed. Graphics pipeline updates can
refer to borrowed surface memory. A viewer must finish using that memory
or copy it before returning from the callback. A web client may also
negotiate encoded H.264 frames for browser decoding. The desktop viewer
gives the client a [decoder](../display/h264/h264.go) instead, which draws
onto the graphics pipeline's surfaces like the other codecs.

## Multiple displays

The [GUI broker](../display/gui/broker.go) coordinates child windows.
It moves them to a new layout when the server confirms it, or before the
replacement connection draws when the client reconnects to resize.
The [web dispatcher](../display/web/dispatcher.go) attaches browser tabs
to monitors in a shared session. All tabs share one Windows login.
It connects the client without holding its own lock, which the
client's callbacks take, some of them before `Connect` returns.
Each [page](../display/web/index.html) waits for the viewer to confirm
that its session is connected before forwarding input. The WebSocket
can already be open during sign-in. A tab that replaces another during
recovery waits too. A newer session status takes precedence over the
[initial state](../display/web/controls.go) sent to the tab.
The landing page maintains the control connection: closing it ends the
session, and the handler closes it when the session ends.

Each [viewer tab](../display/web/session.go) has its own output queues.
The [picture queue](../display/web/picture_queue.go) holds up to 512
paints. Bitmap sources, their encoded copies and H.264 frames share
64 MiB per tab. Each [desktop child window](../display/gui/window_queue.go)
has room for 512 pipe messages and 32 MiB of picture data. These
[limits](../display/internal/picture/budget.go) include unfinished paints,
redraw buffers and writes in progress. The session framebuffer, queue
metadata, controls and audio are separate.

When a picture does not fit, that output stops copying updates until
its sender can [redraw in tiles](../display/internal/picture/tiles.go).
The desktop pipe delivers pending size and lock messages first.
A tab that took H.264 also requests a fresh video stream because the
client's framebuffer lacks the pictures decoded in the browser.

The dispatcher clips [paint updates](../display/web/paint.go) to each
monitor. The [input handler](../display/web/input.go) translates pointer
coordinates back to the virtual desktop using the current monitor position.
A new layout moves the tabs only when the server confirms its desktop
size. Each tab then gets the size of its own part of that desktop.

## Disconnection

The first [Connect](../connect.go) reserves the client under `closeMu`.
Only the [recovery worker](../reconnect.go) can start another attempt.
Until `startSession` installs the reader under the same lock, the caller
running setup owns the channel handlers. [Close](../client.go) cancels
the dial and closes the raw socket to interrupt I/O. Setup can then
finish releasing handlers without racing their construction.

The [client](../reconnect.go) closes `Done()` on each loss and closes the
lost connection's socket before announcing it. The receive loop and
[reactivation](../activation.go) both check the connection's lifetime
after each packet read. They discard packets buffered across shutdown.
Recovery waits for the old reader and heartbeat tasks to stop before
replacing the connection. The new reader can report another loss
immediately, even while the application handles the previous recovery.
`SessionDone()` stays open until final shutdown, including logoff and
local close.
The [library guide](library.md#connection-and-session-lifetime) describes
the order of signals and callbacks.

## Resources

- [Protocol packages](../protocol/)
- [Display adapters](../display/)
- [Microsoft RDP specification](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/)
