# Device redirection

Choose what the remote session can access. Each example below is a fragment
for a [private profile](configuration.md), with one setting per line.
Enable only what you need. The server may disallow a channel even if the
client supports it.

## Clipboard and files

Text and bitmap clipboard sharing is enabled by default. Keep
`no-clipboard true` to disable it. Bitmaps travel only through the
single-window desktop viewer; the browser and multi-monitor viewers share
text. On Linux the desktop viewer uses `wl-copy` and `wl-paste` under
Wayland, both from wl-clipboard, and otherwise `xclip` or `xsel`; it logs
a warning when it finds none. For local files, share an existing
directory under a drive name. The remote desktop can read the contents
of this example share.

```text
drive Docs:/home/alex/Documents/share:ro
```

Replace the path with a dedicated folder you control. Keep `:ro` for
read-only access. Repeat `drive` for additional folders. The server may
shorten names in the device announcement.

Use only disposable copies on writable shares: the remote computer can
change and delete everything in them. If a local program moves or replaces
a file while the remote computer has it open, the client refuses to rename
or delete it through that open file. The check and the operation are
separate steps, so avoid changing the same files on both sides at once.

## Browser media

Use the [web viewer](web-viewer.md) for microphone or camera input. Add
each line only if you intend to use that device.

```text
audio-out stereo,hirate,15ms
audio-in mono,lorate,5ms
camera true
```

The browser requests permission when capture starts. Webcam redirection
uses the browser camera API and an H.264 encoder in single-display web mode
only. It does not require `usb`. The desktop viewer supports audio playback
but rejects microphone input.

| Audio option | Effect |
| --- | --- |
| Omit `audio-out` | Do not request audio playback |
| `audio-out remote` | Play on the remote machine |
| `audio-out` without options | Request local playback, stereo, at least 44100 Hz, 15 ms buffer |
| `audio-in` without options | Request microphone input, allow mono and any rate, 5 ms buffer |
| `stereo` or `mono` | Require at least two channels or allow mono |
| `hirate`, `lorate` or an integer | Set the minimum sample rate to 44100 Hz, zero or the supplied Hz |
| `pcm` | Restrict negotiation to PCM |
| `30ms` | Request a 30 ms buffer |

Combine options with commas, for example `audio-out mono,lorate,30ms`,
`audio-out pcm,48000` or `audio-in stereo,hirate,10ms`.

## Printers

Choose a destination per printer. A directory must already exist. Directory
output saves raw print data in `.prn` files. An IPP destination can submit
a real print job. A combined entry does both.

```text
printer Archive:/home/alex/print:default
printer Office:ipp=http://127.0.0.1:631/printers/office
printer Both:/home/alex/print:ipp=http://127.0.0.1:631/printers/office
```

The default driver is `MS Publisher Imagesetter`.
Append `:driver=HP LaserJet` to request a particular driver or `:default`
to mark the printer as the default. In a shell, quote the entire argument
if the driver name contains spaces. In a profile, leave the quotes out.

Use a separate output directory for each session and printer. Two jobs
can otherwise get the same filename and the second can overwrite the
first. Check the saved file or printer queue before retrying. The remote
application can report success even when saving or printing failed.

## Ports and smartcards

Map a remote name to an accessible local device. These are sample Unix
paths. The smartcard line selects the default backend.

```text
serial COM3:/dev/ttyUSB0
parallel LPT1:/dev/lp0
smartcard
```

On Linux, cancelling a serial read or write can discard queued bytes.
Use a test device if losing that data would matter.

On Linux and macOS, the smartcard backend uses pcsc-lite. The default
socket is `/var/run/pcscd/pcscd.comm`. Supply another socket with
`smartcard /custom/path/pcscd.comm`. On Windows the backend uses WinSCard.

The client speaks pcsc-lite's protocol 4.4, which pcscd 2.5.5 accepts.
If pcscd refuses it, the server sees no smart card service.

## Raw USB on Linux

Raw USB shares the whole device. The client tries to claim every interface
in the active configuration. For example, redirecting a webcam with a
built-in microphone can take both functions away from local applications.
Check device permissions and close applications using the device first.

Use the bus number and device address to select one device. A vendor and
product ID pair can match several devices.

| Profile entry | What it selects |
| --- | --- |
| `usb 1234:5678` | Vendor and product IDs in hexadecimal |
| `usb 1,5` | Bus number and device address in decimal |
| `usb auto` | Newly attached devices, subject to class filtering |

Repeated entries accumulate. Automatic selection excludes classes such
as keyboards and mice (HID), hubs, audio and smartcards. Explicit device
selection does not apply the same filter. Use browser capture for a webcam
unless you specifically need device-level forwarding.

## Resources

- [Compatibility by feature](compatibility.md)
- [Redirection options in the CLI](cli.md#redirect)
- [Browser video encoder support](https://developer.mozilla.org/en-US/docs/Web/API/VideoEncoder/isConfigSupported_static)
- [Device channel implementations](../protocol/rdpdr/)
- [Linux USB backend](../protocol/urbdrc/usbdevfs_linux.go)
