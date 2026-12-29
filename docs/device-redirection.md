# Device redirection

Choose what the remote session can access. Each example below is a fragment
for a [private profile](configuration.md), with one setting per line.
Enable only what you need. The server may disallow a channel even if the
client supports it.

## Clipboard and files

Clipboard sharing is enabled by default. Set `no-clipboard true` to
disable it, including file drops and file pastes. All viewers share
text. The single-window desktop viewer also shares bitmaps. On Linux
the desktop viewer uses
`wl-copy` and `wl-paste` under Wayland, both from wl-clipboard, and
otherwise `xclip` or `xsel`. It logs a warning when it finds none.

### Send selected files

Use the single-window desktop viewer with a server that supports
[clipboard file streaming](compatibility.md#viewer-capabilities).
Select up to 32 regular files. Leave folders and symbolic links out.

- **Copy and paste on Linux.** In Dolphin or GNOME Files, select the
  files and press Ctrl+C. Open the destination folder in the remote
  session and press Ctrl+V. Review the selection and choose
  **Share and paste**. The viewer sends Ctrl+V once the server accepts
  the offer.
  Switching windows alone keeps the file selection local. This needs
  `wl-paste` and `wl-copy` on Wayland or `xclip` on X11. With `xsel`,
  use drag and drop. Cut and plain-text paths cannot authorize a transfer.
- **Drag and drop.** Drag files from one local folder onto the viewer.
  Review the selection and choose **Share**. Then open the destination
  folder on the remote desktop and press Ctrl+V yourself.

Check the remote computer and all file names before approving. Choose
**Next** for more names. Choose **Cancel** or press Escape to stop
before approval.

After approval, the remote computer can read the files immediately.
The offer includes their names without their local paths. Keep the
files unchanged until the copy finishes. Escape has no effect while
the viewer waits for the remote clipboard. A blocked send can keep
the dialog open past its ten-second timeout.

A new copy on the shared clipboard, disabling sharing or losing the
connection ends the offer. After reconnecting, drop the files again.
If copying the same paths again in a file manager does not open a new
approval dialog on Ctrl+V, drag the files into the viewer to review
the selection again.

Both methods send local files to the session. For transfers back, a
writable redirected folder is an option if the server supports drives.

Library callers can enable `Options.Clipboard` and `Options.ClipboardFiles`,
pass explicitly selected absolute paths to [PrepareClipboardFiles](../clipboard.go),
and show the destination and [FileOffer.Names](../protocol/cliprdr/files.go)
before calling `Share`. Its context bounds the wait for acknowledgement.
A file open or a channel write in progress can delay its return.
Success means the server accepted the offer. It may still decline a
paste or lack a working file mount. If the user already requested a
paste, call `Client.PasteClipboardFiles` with the accepted offer to
send Ctrl+V while that offer is still current.

### Share a folder

On servers that support drive redirection, you can share a directory
under a drive name. The remote desktop can read the contents of this
example share.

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

Programs on the remote computer can open a file for themselves alone, or
only let others read it, and the client refuses opens that conflict. It
also refuses conflicting locks on parts of a file. It does not check reads
and writes against those locks, so they protect only programs that use
them. Both cover one session and one `drive` entry: programs on your
computer and other sessions can still open and change the file.

Each drive handles one request at a time. Up to 64 more can wait,
with up to 4 MiB of request data between them. The first waiting
request can exceed that size. If another request has to wait for room,
the session stops reading screen and sound updates too. Closing the
connection or starting recovery interrupts that wait and discards
queued requests. A drive operation already in progress can finish
later. Its files close once it returns, without holding up reconnect.

With `-log RDPDR`, the `drive requests` line at cleanup gives each
active drive's request count, peak waiting count and bytes, largest
request and number of waits for room (`stalls`). The `largestReply`
figure covers all devices on the connection, including other drives.

For each directory search the client reads up to 128 names at a time
and saves only matching names, in sorted order. Searches on one drive
share an 8 MiB limit for the names and the slots that hold them. A
search that would exceed the limit returns
`STATUS_INSUFFICIENT_RESOURCES` before sending any results. Try a
narrower pattern or finish other searches on that drive. The client
frees the space when it sends the last result, starts a new search on
the same handle or closes the handle.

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

Printer addresses start with `ipp://`, `ipps://`, `http://` or `https://`.
The first two use port 631 unless the address names another. For `ipps://`
and `https://` the system must trust the printer's certificate, and many
printers sign their own.

A saved job never replaces an existing file: if its name is taken, it
gets `_2`, `_3` and so on. The client tells the remote computer that a job
failed when no destination took it. A combined entry succeeds if either
one did, and the log (`-log`) names the one that failed.

An IPP printer must confirm each job. If its reply is lost, unusable or
later than 60 seconds, the client reports a failure without sending the
job again, though the printer may still print it. Check the printer queue
before retrying. The remote application may not show the failure.

Each printer works through its jobs in the background, one at a time and in
order, so a slow printer does not hold up the session. Disconnect only once
your jobs are printed: closing the session or losing the connection drops
unfinished jobs and stops IPP submissions. Jobs the remote computer had
finished sending are still saved if the printer has a directory, unless the
client exits first.

## Ports and smartcards

Map a remote name to an accessible local device. These are sample Unix
paths. The smartcard line selects the default backend.

```text
serial COM3:/dev/ttyUSB0
parallel LPT1:/dev/lp0
smartcard
```

Only one remote program can open a given serial or parallel port at a
time. A second open returns `STATUS_SHARING_VIOLATION` and leaves the
first open usable. Reopening the port gives it a new file ID. Requests
with the old ID cannot read, write, change settings or close the port.

Each serial or parallel port handles reads in order. Up to 64 reads
can be outstanding, including the active read, requesting at most
16 MiB in total. The client refuses requests beyond either limit
with `STATUS_INSUFFICIENT_RESOURCES`. The program can retry once
a read completes.

A remote program can abort its serial reads and writes while keeping
the port open. Received bytes stay available unless it also asks to
discard them. Closing a port cancels pending reads and discards any
partial input the client held for that open port.

A program can set the serial wait mask to `RXCHAR` (1) to be notified
when input arrives. `WAIT_ON_MASK` reports new input once, even if a
read already took the bytes. Waiting leaves the data available to read.
Bytes already queued when the program sets the mask do not count.

Only one wait can be pending per port. Setting the mask again or
resetting the port completes that wait with zero. A zero mask disables
events. Closing the port cancels the wait. Other mask bits, a second
wait and a wait with events disabled return `STATUS_INVALID_PARAMETER`.

On Linux, opening or resetting a serial port requests raw mode at
9600 baud with eight data bits, no parity and one stop bit (8N1).
If your device needs a different line format, set it again after
opening or resetting the port.

For hardware flow control on Linux, enable both RTS handshaking and
CTS output flow control. The driver owns RTS until you disable the pair.
Requests to raise or lower RTS manually during handshaking fail.
Fixed DTR and RTS levels require a device with those modem lines.
Changing DTR leaves the terminal's hang-up-on-close setting alone.

Windows also supports independent DTR and RTS handshaking and RTS
toggle on drivers that provide them. The Unix backend rejects DTR
handshaking, RTS toggle and one-sided RTS/CTS requests with
`STATUS_NOT_SUPPORTED`.

If a serial device disconnects, a query for its characters, flow mode
or queue sizes can fail. A failed reset keeps the client's previous
timeouts and wait mask.

On Linux, `SET_XOFF` pauses local serial output and `SET_XON` resumes
it. Neither request sends a character to the device. Reads continue
during the pause, and write timeouts still apply. Closing the port
cancels a paused write and releases the pause for the next open.

On Linux and macOS, the smartcard backend uses pcsc-lite. The default
socket is `/var/run/pcscd/pcscd.comm`. Supply another socket with
`smartcard /custom/path/pcscd.comm`. On Windows the backend uses WinSCard.

The client speaks pcsc-lite's protocol 4.4, which pcscd 2.5.5 accepts.
If pcscd refuses it, the server sees no smart card service.

If another application holds a smart card transaction, the session
can still process Cancel and EndTransaction. Other commands on the
same card handle wait in order. Connect, GetStatusChange, BeginTransaction
and commands queued behind a transaction share a limit of 32 pending
calls per device. Additional waits return `SCARD_E_SERVER_TOO_BUSY`.

A successful Cancel completes pending waits on that context with
`SCARD_E_CANCELLED`. If a local reader call takes longer to stop,
it keeps its slot until it returns. The client releases any card or
transaction acquired after cancellation. Closing the session drops
unsent replies and waits for sends already in progress.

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
| `usb auto` or `usb *` | Newly attached devices, subject to class filtering |

In a vendor and product pair, a single zero ID matches any value in
that position. For example, `usb 1234:0000` selects every product from
vendor `1234`. Bus numbers and addresses are literal. The client
rejects all-zero numeric pairs such as `0000:0000` and `0,0`.
On the command line, quote the star as `-usb '*'` to prevent shell
expansion.

Repeated entries accumulate. Automatic selection excludes classes such
as keyboards and mice (HID), hubs, audio and smartcards. Explicit device
selection does not apply the same filter. Use browser capture for a webcam
unless you specifically need device-level forwarding.

## Resources

- [Compatibility by feature](compatibility.md)
- [Redirection options in the CLI](cli.md#redirect)
- [Browser video encoder support](https://developer.mozilla.org/en-US/docs/Web/API/VideoEncoder/isConfigSupported_static)
- [Device channel implementations](../protocol/rdpdr/)
- [Windows serial wait semantics](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntddser/ni-ntddser-ioctl_serial_wait_on_mask)
- [Windows serial flow control modes](https://learn.microsoft.com/en-us/windows/win32/api/winbase/ns-winbase-dcb)
- [Linux modem line controls](https://man7.org/linux/man-pages/man2/TIOCMSET.2const.html)
- [Linux USB backend](../protocol/urbdrc/usbdevfs_linux.go)
