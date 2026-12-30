# CLI reference

Use these flags with the [client binary](../REQUIREMENTS.md). Brackets mark
optional arguments. The defaults below apply to the CLI before loading a
[configuration file](configuration.md). See [Run examples](../RUN_EXAMPLES.md)
for full commands. Use `-host` for the destination. Positional arguments
are rejected, including any text after `--`. A flag that requires a value
consumes the next argument even when it begins with a dash.

## General

| Flag | Default | Description |
| --- | --- | --- |
| `-version`, `--version` | off | Print version and exit before connecting |
| `-help`, `-usage` | off | Print usage and exit before connecting |
| `-config file` | automatic | Use one profile. An empty path stops startup. See [file selection](configuration.md#file-selection-and-overrides) |

## Connection

| Flag | Default | Description |
|------|---------|-------------|
| `-host` | required except with single-window `-gui` | RDP server hostname or IP. The [connection form](gui-viewer.md#connection-form) can prompt for it |
| `-port` | 3389 | Decimal RDP port, 1 to 65535. With no host configured, a name entered in the form uses this port unless you type another one |
| `-user` | OS user | Username, defaults to the local user when available |
| `-pass` | none | Password. Prefer a [private profile](configuration.md#private-session-file) |
| `-domain` | none | Windows domain |
| `-cookie` | none | Routing cookie |
| `-require-nla` | false | Refuse to connect without NLA, so that the password is sent only through CredSSP. See [server identity](security.md#server-identity) |
| `-require-tls` | false | Refuse Standard RDP Security, the mode without TLS. NLA stays optional and any certificate is accepted |
| `-single-auth-attempt` | false | Stop version probes, TLS fallback and automatic reconnects if NLA fails after sending credentials, to avoid account lockouts |

## Display

| Flag | Default | Description |
|------|---------|-------------|
| `-display N[,P]` | one | Request 1 to 16 monitors. P is the zero-based primary index (default 0) and must be less than N. Requires `-web` or `-gui` |
| `-depth` | 32 | Color depth in bits per pixel (8, 15, 16, 24 or 32). Zero selects 32. Other values in the 16-bit range fall back to 24 in the initial request |
| `-desktop-scale` | 0 | DPI zoom percent (100/125/150/175/200/225/250/300/350/400/450/500, 0 = off) |
| `-device-scale` | 0 | Physical DPI tier (100, 140 or 180). The initial request includes it only when `-desktop-scale` is enabled. In that case, zero and unsupported 16-bit values select 100 |
| `-no-gfx` | false | Disable RDPGFX graphics pipeline (EGFX) |
| `-no-avc` | false | Do not offer H.264/AVC to the server |
| `-no-dpr` | false | Use logical dimensions for a single display |
| `-interpolate` | false | Request bilinear interpolation when scaling |
| `-grab-keyboard` | on | Desktop viewer on Linux: send shortcuts such as the Windows key and Alt+Tab to the remote while it has the focus. `-grab-keyboard=false` keeps them local |
| `-keyboard` | scancode | Select `scancode` (remote layout) or `unicode` (local layout) |
| `-gui [WxH]` | none | Graphical desktop viewer (default 1600x900). Without a host or password it opens the [connection form](gui-viewer.md#connection-form) |
| `-web [port]` | off | Web viewer (bare flag selects 8080) |

Multiple monitors require [server support](library.md#monitor-layouts).
If setup reports that the server does not support a multi-monitor
layout, retry with `-display 1`.

## Session

| Flag | Default | Description |
|------|---------|-------------|
| `-admin` | false | Connect to console (admin) session |
| `-heartbeat` | 10 | Seconds without a sign of life before the connection [counts as lost](library.md#defaults) (0 = disable); a negative count, or one too large for a duration, is refused |
| `-auto-reconnect` | on | Toggle automatic reconnection |
| `-reconnect-attempts` | 10 | Attempts per lost connection (0 = unlimited). The client accepts negative counts and skips all retries |
| `-exit-on-disconnect` | false | With `-web`, stop when the session is lost or cannot start, instead of offering [Retry](web-viewer.md#lost-and-ended-connections); refused with `-gui` |

On Linux the viewers turn the picture grey under a notice once the
remote computer has left what the client sent unanswered for two
seconds, or for a quarter of a `-heartbeat` under 8.
`-heartbeat 0` turns that notice off too.

The retry limit applies to unexpected connection loss. After setup,
each outgoing packet has a [30-second write deadline](library.md#defaults).
A timeout can trigger reconnection even with `-heartbeat 0`.

The first attempt waits up to a second. Each later attempt doubles
the maximum wait up to 30 seconds. Ten attempts wait about one and a
half to three minutes in all. Even with unlimited retries, recovery
stops if the server rejects credentials, disconnects or redirects the
session, or cannot accept the saved multi-monitor layout.

Ctrl+C in the terminal or SIGTERM closes the session, prints the
reason and, with `-stats`, the session's total, then exits with
status 0. In headless mode and with a direct GUI connection, this
also interrupts the initial dial or handshake. A connection that
already failed still exits with status 1. A second signal forces an exit.

After a successful connection the headless and desktop modes can exit
with status 0 even after retries run out. Check the disconnect message
on standard error in those modes. See [Logging](#logging) for the web
viewer's exit codes.

## Visual effects

The CLI enables all visual effects by default. To turn one off, use
`-wallpaper=false` on the command line or `wallpaper false` in the
[config file](../gopher-rdp.conf). A bare flag enables that effect.
`-disable-visuals` overrides all individual settings.
The Go library has [separate defaults](library.md#defaults).

| Flag | Default | Description |
|------|---------|-------------|
| `-wallpaper` | on | Desktop wallpaper |
| `-window-drag` | on | Window contents while dragging |
| `-menu-animations` | on | Menu animations |
| `-theming` | on | Visual themes (Aero/Luna) |
| `-cursor-shadow` | on | Cursor shadow |
| `-cursor-settings` | on | Cursor blink settings |
| `-font-smoothing` | on | ClearType font smoothing |
| `-desktop-composition` | on | Desktop composition (Aero Glass) |
| `-disable-visuals` | off | Disable all visual effects |

## Redirect

| Flag | Default | Description |
|------|---------|-------------|
| `-no-clipboard` | false | Disable clipboard redirection |
| `-audio-out [opts]` | disabled | Use `remote` for server playback or request local playback (defaults to `stereo,hirate,15ms`) |
| `-audio-in [opts]` | disabled | Request microphone input (defaults to `mono,lorate,5ms`, web only) |
| `-drive name:/path` | none | Share local directory as network drive (repeatable). Append `:ro` for read-only |
| `-printer name:/path` | none | Redirect printer (repeatable). Save jobs to dir and/or submit via IPP |
| `-serial name:/dev/path` | none | Redirect a serial port (repeatable) |
| `-parallel name:/dev/path` | none | Redirect a parallel port (repeatable) |
| `-smartcard [socket]` | none | Select WinSCard on Windows or pcsc-lite on Linux and macOS |
| `-usb auto`, `-usb '*'` | none | Redirect eligible newly attached devices on Linux |
| `-usb vid:pid` | none | Select by hexadecimal vendor and product IDs on Linux (repeatable). A single zero ID is a wildcard. Two zero IDs are invalid |
| `-usb bus,addr` | none | Select by decimal bus and device address on Linux (repeatable). The pair `0,0` is invalid |
| `-camera` | false | Enable webcam redirection via RDPECAM (web viewer only) |

See [device redirection](device-redirection.md) for audio, drive, printer,
port, smartcard, USB and camera combinations. Use `-flag=false` to disable
a boolean flag such as `-auto-reconnect`. Use `-gui=1920x1080` or
`-web=8080` to give an optional argument explicitly.

## Logging

The CLI prints session status to stderr even without `-log`. The desktop
viewer reports whether you closed the window or pressed Right Ctrl+F4.
If the server disconnects, the CLI includes the reason it sent. For
example, `provider-initiated, reason=1` identifies who initiated the
disconnect but cannot tell you whether the server shut down.

During automatic recovery, `Connection lost, reconnecting...` means
the session is still open. A line such as
`Reconnect attempt 2 of 10 in 1.4s (last error: ...)` follows before
each attempt. Watch for `Reconnected` or the final reason. When the
attempts run out, the final reason names their number and the last
attempt's error.
Closing a disconnected viewer leaves that final message intact.

`Press Retry in the browser` means that the web viewer is still running.
Its page can connect again. If you already [closed the tab during setup](web-viewer.md#open-a-session),
stop the process with Ctrl+C. A script can use `-exit-on-disconnect`
to skip the wait for Retry. The web viewer
exits with code 1 if its last session was lost or could not start, and
with 0 if you or the server ended it.

| Flag | Default | Description |
|------|---------|-------------|
| `-log [COMP,...]` | disabled | Enable logging to stderr, optionally filtered by component |
| `-log-level` | info | Set the threshold to `all`/`trace`, `debug`, `info`, `warn` or `error` |
| `-log-file [name]` | stderr | With `-log`, create or truncate the named file (default `gopher-rdp.log`); the multi-monitor viewer's windows log to it too |

Use a comma-separated filter such as `-log RDP,WEB`. Component names
include `RDP`, `TPKT`, `NLA`, `X224`, `MCS`, `SEC`, `LIC`, `PDU`,
`FASTPATH`, `POINTER`, `EGFX`, `CLEARCODEC`, `DVC`, `DISP`, `CLIPRDR`,
`RDPSND`, `AUDIN`, `RDPDR`, `URBDRC`, `RDPECAM`, `BITMAP`, `GUI` and `WEB`.

## Profiling

| Flag | Default | Description |
|------|---------|-------------|
| `-cpu-profile file` | none | Write CPU profile to file |
| `-mem-profile file` | none | Write heap profile to file on exit |

Give the log, CPU profile and heap profile separate files. The client
checks each destination against the active configuration file but
allows two outputs to use the same file. The heap profile can then
overwrite the log on exit.

At startup the CLI also attempts to serve Go profiling endpoints on
`localhost:6060`. This is separate from the [web viewer](web-viewer.md).
It answers only requests addressed to a loopback name and leaves out
`/debug/pprof/cmdline`, which would show the password. If the port is
occupied the viewer can still run. Treat profiles and logs as sensitive
diagnostics. CPU profiling starts before the connection attempt. On
exit, even after a connection error, the CLI finishes the CPU profile
and writes the requested heap profile. A forced stop can prevent both.

## Statistics

| Flag | Default | Description |
|------|---------|-------------|
| `-stats interval` | none | Print received bytes and frame times at this interval, such as `10s` and at least `1s`, and in total when the session ends |

The lines go to standard error, also without `-log`:

```text
Stats: received 2.9 MB in 3.0 s, 966.8 kB/s (graphics 2.9 MB, fast path 0 B, slow path 0 B, audio 0 B, other 900 B); 83 frames, 27.7/s; drawn after 8.96 ms, 95% within 19.97 ms; shown after 10.50 ms, 95% within 37.89 ms; input after 0.02 ms, 95% within 0.05 ms
```

- **Received** counts the server's packets after the sign-in, without TLS.
  *Graphics* is the graphics pipeline. *Fast path* and *slow path* carry
  drawing without it, the pointer and session control. *Other* is the
  clipboard, devices and other channels. When a graphics or audio message
  spans several static channel packets, only the last packet can count
  toward *Graphics* or *Audio*. Earlier packets count toward *Other*.
  A slow-path packet can count in the next interval and the final
  disconnect packet can be missing from the total.
- **Drawn** is the median and 95th percentile of the time from the arrival of
  a frame's first packet until the program has decoded it and handed it to
  the viewer. The web viewer's page decodes H.264 itself, so for H.264 this
  leaves the decoding out.
- **Shown** ends when the viewer draws its window with the frame. The page
  reports that to the program, which adds the way back. A page in a hidden
  tab reports nothing. The desktop viewer with several displays does not
  report it either.
- **Input** measures each successful input packet write, including the
  wait for another writer, such as a drive sending file data. It includes
  the initial lock key synchronization. A wheel turn can produce several
  samples, excluding the pauses between packets.

Network delay is not included, since the client does not know when the server
sent a frame.

## Resources

- [Flag definitions and command dispatch](../client/main.go)
- [Go diagnostics](https://go.dev/doc/diagnostics)
