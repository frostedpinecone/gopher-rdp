# Compatibility

Use the tables to select a build and decide what to check on your own
system. A build target means the code can be compiled for that platform.
A working session also depends on the remote server, its policies, local
permissions and hardware.

## Client platforms

| Client OS | Web and headless | Desktop | Raw USB | Smartcard backend |
| --- | --- | --- | --- | --- |
| Linux | Default build | `gui` tag | Linux usbdevfs | pcsc-lite |
| Windows | Default build | `gui` tag | Unavailable | WinSCard |
| macOS | Default build | `gui` tag, verify on target | Unavailable | pcsc-lite |

`just package` builds the web client for amd64 and arm64 on all three
systems. The [non-Linux USB backend](../protocol/urbdrc/usbdevfs_stub.go)
reports unsupported device access. Smartcard support still requires a reader,
local middleware and a server that accepts smartcard redirection.
Smartcard redirection has been checked against pcscd 2.5.5 without a
reader. [Simulated reader tests](../protocol/rdpdr/scard_wait_test.go)
cover held transactions, cancellation and shutdown. A live session
with a card remains untested. The WinSCard backend has only been compiled.

Serial and parallel ports are tested on Linux. Each port has separate
[read and write queues](device-redirection.md#ports-and-smartcards).
Close interrupts pending reads and waits for the reader to stop before
releasing the handle. On Unix, if Go cannot poll a parallel device,
the client retries non-blocking transfers that would otherwise wait.

On Linux the client applies serial timeouts, handles receive and
transmit aborts and supports `RXCHAR` waits for new input. The same
code builds for macOS but has not been tested there. Flow control and
modem lines use platform-specific requests. Speed and line format still
use Linux settings and are expected to fail on macOS.

Windows uses overlapped serial I/O and the driver's timeouts, aborts
and `WaitCommEvent` for `RXCHAR`. Tests check the Windows flow control
values on Linux. Native Windows calls and physical modem line changes
remain unverified.

## Viewer capabilities

| Feature | Web | Native window | Headless CLI |
| --- | --- | --- | --- |
| Display and keyboard input | Browser | Ebitengine | No display |
| Multiple monitors | One tab per monitor | One window per monitor | Unavailable |
| [Local files for paste](device-redirection.md#send-selected-files) | Unavailable | Single window, by drop or Linux file-manager copy | Unavailable |
| H.264 | Decoded by the browser (single display) | Decoded with OpenH264 on Linux and macOS, if installed | No viewer |
| Sound playback | Browser audio | Desktop audio | No playback UI |
| Microphone | Browser permission required | CLI rejects this combination | No capture UI |
| Webcam | Browser capture and H.264 encoding (single-display web only) | No capture UI | No capture UI |
| Raw USB | Linux backend | Linux backend | Linux backend |
| Remote pointer shape | Browser cursor | Drawn by the viewer | No display |

Both methods require clipboard file streaming and long format names.
A user confirmed that dropping files and pasting them worked with
Windows. [KRDP 6.8.4](https://github.com/KDE/krdp/blob/v6.8.4/src/Clipboard.cpp#L117-L121)
disables file streaming, so neither method can deliver files through
its clipboard. The X11 window tests with xrdp 0.10.1 verified both
workflows through acceptance and file name decoding. The container
lacked a FUSE mount for reading the bytes.

The Linux clipboard reader was tested with Dolphin 26.12.0 on X11 and
Wayland. Tests for [GNOME Files](https://github.com/GNOME/nautilus/blob/main/src/nautilus-clipboard.c)
use sample clipboard data. A full file-manager paste into a Windows
folder still needs a live check.

Neither viewer follows a pointer the server moves, as Windows' "snap
to the default button" setting or an application that moves the
pointer does: a page cannot move the system pointer, and Ebitengine has
no call for it, so the pointer stays where the local mouse is. The
native window draws the session's pointer into each frame, because
Ebitengine offers only its predefined pointer shapes, so the pointer
can trail the mouse by a frame.

For browser capture, check permission to use the device and support for
the requested encoder configuration. Browser name alone is insufficient.
The [capture implementation](../display/web/index.html) requests AVC in
Annex B format. Support for decoding remote graphics does not imply
support for encoding camera input.

## Servers

Servers built on FreeRDP's server library, such as KDE's KRDP and
`freerdp-shadow-cli3`, take one more round trip than Windows to finish
an NLA sign-in. Their first answer repeats the client's `pubKeyAuth` or
leaves it out, so the client sends it again and checks the server's own.
Earlier builds stopped at that answer with
`ntlm seal: MAC verification failed`, even with the correct password.
KRDP 6.8.4 sends its pointers as 32-bit images without an AND mask,
which earlier builds showed transparent, or only their white parts in
the desktop viewer.

On KDE neon with KWin and KRDP 6.8.4, a native Wayland application
received a press and a release for each of the Back and Forward mouse
buttons through the library, the Chromium viewer and the desktop viewer.
The [Docker tests](development.md#test-a-change) also checked folder
navigation in Dolphin 26.08.3 and page navigation in Firefox 162
through both viewers. Back and Forward changed folders and pages, and
the local Chromium tab stayed on the viewer.
Other applications decide how to use those buttons.

KRDP before 6.8.0 does not pass Back and Forward on. According to its
source it announces extended mouse events and accepts them, but its
sessions map only the left, middle and right buttons and log
`Unsupported mouse button` for any other
([6.7.5](https://github.com/KDE/krdp/blob/v6.7.5/src/PortalSession.cpp)).
From 6.8.0 it sends them to KWin as `BTN_SIDE` and `BTN_EXTRA`
([6.8.0](https://github.com/KDE/krdp/blob/v6.8.0/src/EiConnection.cpp)).
The client cannot tell the two apart, so on an older KDE host both
buttons do nothing in every application. KRDP carries Plasma's version
number, which `plasmashell --version` prints in the session.

With `RequireNLA` enabled, KRDP 6.8.4 and Windows 11 Enterprise 26H2
both returned to the existing desktop after a broken TCP connection
without asking for another sign-in. KRDP starts a new connection's
input a moment after the client reports recovery: a click sent in that
instant was lost, and one sent five milliseconds later arrived. Both
viewers resume input with that report. In twelve reconnects each, a
Forward click made as the reconnect dialog closed changed Dolphin's
folder: within 5 ms of the dialog's end in the desktop viewer and
about 20 ms in the browser. A program that sends input at once can
wait for the
[first frame on the new connection](library.md#send-input).

According to its
[source](https://github.com/KDE/krdp/blob/v6.8.4/src/InputHandler.cpp),
KRDP 6.8.4 ignores the Caps Lock, Num Lock and Scroll Lock states in a
client's Synchronize event and only releases the keys it still holds.
The session therefore keeps its own lock states when a viewer
[sends the local ones](gui-viewer.md#session-shortcuts).

xrdp 0.10.1 offers TLS and Standard RDP Security but no NLA, so the CLI
with `-require-nla`, or a program that sets the library's `RequireNLA`,
cannot sign in to it. With `-require-tls` or `RequireTLS` it can, unless
`security_layer=rdp` in `xrdp.ini` turns TLS off. Against xrdp 0.10.1 and xorgxrdp 0.10.2 on Debian 13, drawing, keyboard input with X
layouts, Pause, the lock keys, the clipboard's text both ways, the
wheel and the back and forward buttons work, through the library and
through both viewers (`just test-xrdp`); an image copied in the session
reaches the library and the desktop viewer's local clipboard, and a
cursor with alpha reaches the library with its transparency. Some of
xrdp's behaviour limits what reaches the session:

- xorgxrdp holds back the first wheel click after the vertical scroll
  direction changes and sends it with a later click, so a single click
  that reverses the direction does nothing.
- A long turn of the wheel scrolls further than its clicks: a turn of
  six clicks made seven wheel presses in the session, and one of 20
  made 24, as if xorgxrdp pressed once for every 100 units of rotation,
  where a click has 120.
- xrdp loses input that arrives before it has joined the connection to
  the session's X server: about a second for a new session, and up to a
  few hundred milliseconds when connecting to a running one. The local
  Caps Lock and Num Lock that the desktop viewer gives the session as it
  connects are lost that way, so the session keeps its own until they
  are pressed in the viewer. The browser viewer gives them with the
  first key press or click, which comes later.
- In Unicode mode, xrdp types a character only if the keyboard layout
  the client announces, always US English, has it: it drops characters
  such as č and é, emoji and text from input methods.
- xrdp does not offer its clipboard to a new connection: text copied in
  the session before a viewer connects reaches the local clipboard only
  when it is copied again.

Against Windows 11 Enterprise 26H2 (build 26300), in the virtual machine
of `just test-windows`, the NLA sign-in, drawing, keyboard input with
the US and Slovenian layouts, Pause and Ctrl+Break, the lock keys, the
clipboard's text both ways, a bitmap copied in the session, the wheel
and the back and forward buttons work, through the library and through
the browser viewer, which in Unicode mode also types `é`, a Japanese
character and an emoji. Through the single-window desktop viewer the
same works, and so do Win+Pause, Caps Lock changed in another local
window, pasting from a program's own menu, an image to the local
clipboard, files pasted or dropped into a File Explorer folder, copying
after the session was locked and signed in to again, and Windows' own
Japanese input method in scancode mode. In Unicode mode, characters
typed with AltGr, such as `@` on the Slovenian layout, arrive from both
viewers.

In File Explorer, Back and Forward navigate between folders through
both the Chromium viewer and the desktop viewer. Chromium stays on the
session page even with local history available in both directions.

Windows can paste an older copy when a new one follows a paste at once.
Text copied locally right after a paste in the session, and offered to
Windows within a few milliseconds, was not what the next Ctrl+V pasted,
in 30 of 30 tries, even a second after Windows had acknowledged it.
Copied half a second or more after the paste, it was right in 30 of 30
(`TestWindowsPasteDelay`). FreeRDP's `xfreerdp3` 3.33.1, tried the same
way, pasted the older text in 6 of 12.

Windows starts the shared clipboard from the client's side. A client
that connects with nothing copied locally therefore empties the
session's clipboard: what was copied in the session before is gone, and
nothing reaches the local clipboard until something is copied again.
FreeRDP's `xfreerdp3` 3.33.1 does the same. The client cannot leave out
the empty list of formats that causes it: without that list Windows
announced none of the copies made in the session afterwards.

Of wheel events that reach the session together, Windows sometimes
gives a window one fewer: a turn of six clicks sent at once arrived
whole in 4 of 20 turns. The client therefore sends a turn of several
clicks as events of two clicks, 10 ms apart. Sent that way, turns of 3,
6 and 20 clicks arrived whole in 20 of 20 turns each, over a direct
link and over one that delivered the client's packets in clumps every
5 ms; in clumps every 20 ms, one turn of 20 clicks in 20 arrived two
clicks short (`TestWindowsWheelDelivery`). A link that holds packets
back for longer than 10 ms can therefore still shorten a long turn.
Windows gives a window one message with a rotation of 240 for an event
of two clicks, so a program that scrolls one step a message, whatever
its rotation, scrolls half as far.

## What has been tested

Build checks cover Linux and Windows amd64 web and GUI clients, plus the
macOS amd64 and arm64 web clients. Linux loopback checks cover loading the viewer
and monitor selection pages. `just smoke-nla` signs in to FreeRDP's
shadow server on 127.0.0.1, `just test-xrdp` to xrdp in Docker, and
`just test-windows` to Windows 11 in a virtual machine. These checks do
not establish compatibility with other Windows editions or with Windows
Server, media quality or successful physical device forwarding.

For a reproducible live report, record the client revision, OS and CPU,
viewer, relevant browser version, server edition, requested feature and
what appeared at each end. Redact identifying information. See
[troubleshooting](troubleshooting.md) for the first checks to make.

## Resources

- [Build requirements](../REQUIREMENTS.md)
- [MDN VideoEncoder availability](https://developer.mozilla.org/en-US/docs/Web/API/VideoEncoder)
- [MDN microphone and camera permissions](https://developer.mozilla.org/en-US/docs/Web/API/MediaDevices/getUserMedia)
