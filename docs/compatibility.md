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
reader. It has not been tried with a card in a session, and the WinSCard
backend has only been compiled.

Serial and parallel ports are tested on Linux. On macOS a serial port's
settings use Linux system calls, so changing its speed, line control or
flow control is expected to fail there, while reading and writing work;
this has not been tried on macOS. A serial port follows the read and
write timeouts the server sets: on Linux the client times reads and
writes itself, with the same code on macOS, not tried there; on Windows
it hands them to the serial driver, which has only been compiled. A
port's writes wait in a queue of their own, so a device that stops
taking data holds up only that port, and closing the port ends the
write in progress. When a remote program cancels its serial reads or
writes, the client ends them and keeps the received data unless it is
also told to discard it. On Windows, the serial driver does this, which
has only been compiled. A parallel device that Go's poller cannot wait on
keeps a write that has started until the device takes the data or fails
it. On Windows, closing a port cancels its pending I/O first, which has
only been compiled.

## Viewer capabilities

| Feature | Web | Native window | Headless CLI |
| --- | --- | --- | --- |
| Display and keyboard input | Browser | Ebitengine | No display |
| Multiple monitors | One tab per monitor | One window per monitor | Unavailable |
| H.264 | Decoded by the browser (single display) | Decoded with OpenH264 on Linux and macOS, if installed | No viewer |
| Sound playback | Browser audio | Desktop audio | No playback UI |
| Microphone | Browser permission required | CLI rejects this combination | No capture UI |
| Webcam | Browser capture and H.264 encoding (single-display web only) | No capture UI | No capture UI |
| Raw USB | Linux backend | Linux backend | Linux backend |
| Remote pointer shape | Browser cursor | Drawn by the viewer | No display |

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

## What has been tested

Build checks cover Linux and Windows amd64 web and GUI clients, plus the
macOS amd64 and arm64 web clients. Linux loopback checks cover loading the viewer
and monitor selection pages. `just smoke-nla` signs in to FreeRDP's
shadow server on 127.0.0.1, and `just test-xrdp` to xrdp in Docker. These checks do not
establish live Windows server compatibility, media quality or successful
physical device forwarding.

For a reproducible live report, record the client revision, OS and CPU,
viewer, relevant browser version, server edition, requested feature and
what appeared at each end. Redact identifying information. See
[troubleshooting](troubleshooting.md) for the first checks to make.

## Resources

- [Build requirements](../REQUIREMENTS.md)
- [MDN VideoEncoder availability](https://developer.mozilla.org/en-US/docs/Web/API/VideoEncoder)
- [MDN microphone and camera permissions](https://developer.mozilla.org/en-US/docs/Web/API/MediaDevices/getUserMedia)
