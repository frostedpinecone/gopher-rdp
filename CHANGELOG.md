# Changelog

## Unreleased changes in this fork

- Changed the module path to `github.com/frostedpinecone/gopher-rdp`.
  Consumers using this fork should update imports, including subpackages.
- Added library security options `RequireNLA`, `VerifyPeerCertificate`, and
  `SingleAuthAttempt`.
- Restricted the web viewer to loopback (`127.0.0.1`) with a per-session
  token and same-origin checks.
- Confined redirected drive operations to the shared root directory and
  blocked read-only and recursive drive deletions.
- Hardened allocation and bounds checks across ZGFX, planar, MPPC, RDPDR,
  CLIPRDR, NLA, and EGFX decoders and virtual channels.
- Preserved wrapped error causes in connection errors, queued early display
  resizes until the display channel opens, and forwarded the extended-key
  flag from the web viewer.
- Updated Go to 1.26, refreshed dependencies, and fixed configuration tests
  and Windows compilation.
- Improved browser shutdown, monitor audio delivery, and error reporting for
  viewer pages, control messages, WebSocket upgrades and pongs, USB detaches,
  and PPM screenshot dumps.
- Isolated queued camera samples and concurrent responses.
- Fixed Linux USB redirection for devices with multiple configurations or
  gaps in interface numbering. The client now tries to detach the driver
  and claim each interface in one operation. On older kernels, it checks
  for existing `usbfs` claims before detaching the driver separately.
- Limited desktop clipboard commands to five seconds and corrected error
  reporting when image transfers fail.
- Fixed 15-bit bitmap sizing and bottom-up cropping across web monitors.
  The web viewer now skips incomplete rectangles in a frame.
- Fixed microphone volume when converting bit depths and mixed both stereo
  channels into mono. The web viewer drops malformed microphone packets.
- Preserved extended keys across browser tabs and fixed cropped updates at
  the bottom of the desktop. The viewer now checks monitor dimensions,
  scale values and H.264 metadata before encoding them.
- Kept clipboard images intact when the web viewer reuses its input buffer.
- Fixed clipboard transfers when a copy offers both text and an image.
  The client now requests one format at a time and discards pending data
  when sharing is disabled.
- Preserved translucent clipboard colors, corrected bitmap row offsets and
  checked clipboard lengths on 32-bit builds. Outgoing images must fit
  within 64 MiB after conversion to a bitmap, including the message headers.
- Fixed ADPCM recording when a PCM sample spans two writes or the server
  switches formats during a send. Playback and recording now reject invalid
  block sizes and derive missing sample counts from the block layout.
- Kept concurrent dynamic channel messages from mixing fragments. Invalid
  channel IDs and oversized fragments are discarded before delivery.
- Fixed error handling for short transport writes and incomplete X.224
  negotiation records. Display control now checks the server's monitor
  count before sending a layout.
- Corrected MCS payload lengths from 16,384 through 32,767 bytes. The
  client rejects payloads that cannot fit a single MCS packet. Virtual
  channels continue to split larger messages across packets.
- Checked BER field sizes, server channel lists and multi-monitor desktop
  dimensions during connection setup. Fixed-width client names now keep
  complete UTF-16 characters and reserve space for the terminator.
- Fixed Demand Active decoding so the session ID stays separate from
  capability data. The client rejects incomplete capability blocks and
  Confirm Active packets larger than 65,535 bytes.
- Checked redirection field lengths before slicing the packet on 32-bit
  systems.
- Fixed NSCodec colors on padded rows and kept support for tightly packed
  images. NSCodec and ClearCodec now apply the graphics pipeline's 256 MiB
  limit to each decoded RGBA bitmap and reject invalid run lengths.
- Fixed ClearCodec subrectangles spilling into the next row. Cached glyphs
  can change shape only when the pixel count stays the same.
- Fixed colors in planar bitmaps that use YCoCg, including images with
  subsampled chroma and odd dimensions.
- Interleaved RLE now rejects incomplete and oversized pixel runs at every
  supported color depth. Both RLE decoders apply the 256 MiB surface limit
  based on the RGBA image size.
- MPPC now accepts matches that fill the history window exactly and
  enforces the correct limit for each version, 8 KiB for RDP 4.0 and
  64 KiB for RDP 5.0.
- ZGFX now writes both single and multipart messages from the start of
  the destination buffer. It checks the declared multipart size before
  each write and rejects incomplete tokens and invalid padding counts.
- Fixed EGFX surface and cache copies that could spill into the next row
  or paint only part of a destination. Truncated fill and copy commands
  now leave the surface unchanged.
- EGFX checks command lengths and AVC region counts before converting
  them to native integers on 32-bit systems.
- Fixed a data race when resizing a desktop viewer window. Each delayed
  resize request now sends the size it was started for.
- Added a connection form to the desktop viewer. Started with `-gui` and
  no host or password, the window asks for the computer, user name,
  password and domain, shows connection errors and turns into the
  session once connected.
- The single-window desktop viewer keeps the session's last frame,
  dimmed, when the connection drops or the session ends, and shows a
  dialog over it instead of a black "Disconnected" screen. While the
  client reconnects, the dialog shows the attempt, the attempt limit, a
  countdown and the last error, and Cancel stops reconnecting. When
  the session ends, the dialog says why in plain words with the error
  below. After a logoff or another end the server starts, the window
  now stays open until you close the dialog, instead of closing at
  once. Multi-monitor windows are unchanged.
- The desktop viewers now send the extended-key flag. Without it the
  Windows keys did nothing on a Windows server, and arrows, Home, End,
  Page Up, Page Down, Insert, Delete, right Ctrl, right Alt (AltGr),
  numpad Enter, numpad divide, Print Screen and the context menu key
  arrived as other keys, such as their numeric-keypad twins.
- The desktop viewer's windows have the X11 window class `gopher-rdp`, so
  window manager rules, such as KWin's, can match them.
- NLA sign-in now works with servers built on FreeRDP's server library,
  such as KDE's KRDP. When the server's reply repeats the client's
  `pubKeyAuth` or leaves it out, the client sends `pubKeyAuth` again
  instead of failing with `ntlm seal: MAC verification failed`.
- On Linux, the desktop viewer grabs the keyboard while it has the focus,
  so the Windows key, Alt+Tab and other desktop shortcuts reach the remote
  instead of acting locally, such as opening KDE Plasma's launcher.
  `-grab-keyboard=false` keeps them local.
- Changed the desktop viewer's disconnect shortcut from F12 to
  Right Ctrl+F4. F12 now reaches the remote desktop when the viewer
  receives it. See [session shortcuts](docs/gui-viewer.md#session-shortcuts).
- The CLI now reports the disconnect shortcut, a window close, a server
  disconnect or exhausted retries even with logging off. Applications
  can read the first disconnect reason with `Client.DisconnectCause()`
  and record a local reason with `Client.CloseWithCause`.
- Fixed a race that could leave another monitor window open after
  Right Ctrl+F4 or a server disconnect.
- NLA sign-in now checks the mechListMIC that the server sends with its
  final SPNEGO token and stops when it does not verify. A server that
  sends none is still accepted.
- RemoteFX now applies simple tile differences and repeated updates in
  order. Invalid block and stream lengths leave cached tiles unchanged.
  Fixed color overflow in bright or saturated pixels.
- Fixed cached bitmaps with variable-length fields, padded rows and
  compression headers. Indexed brushes now use the session palette.
- Preserved full 256-byte glyph fragments. Invalid glyph indices and
  incomplete glyph batches leave earlier cache entries intact.
- Fixed drawing after a truncated order. Later updates now reuse the
  last complete order's fields and clipping rectangle. New sessions and
  reactivated desktops also handle an implicit first PatBlt correctly.
- Fixed drawing order alignment after frame markers and GlyphIndex
  updates that carry the coordinate delta flag.
- Fixed missing polylines, gaps at shared XOR vertices and clipped
  ellipse edges. Incomplete point lists no longer draw partial shapes.
- Fixed inline FastGlyph bitmaps, text positioning and transparent
  backgrounds in both rendering paths. Desktop saves now check the full
  cache range before converting pixel offsets to bytes.
- Fixed screen copies whose source lies partly off the screen, and text
  and rectangles that extend past the left or bottom edge, which drew
  shifted or stale pixels. Updates sent to the viewer, including 8-bit
  bitmaps at the edge, now cover only visible pixels. Solid brush fills
  are faster.
- Uncompressed bitmap updates are no longer drawn upside down. Rows padded
  to four bytes now decode correctly, a bitmap larger than its destination
  shows its top-left part, and a rectangle whose length fits neither row
  layout is dropped. Framebuffer reads and writes keep each pixel in
  place when a rectangle extends past the screen's edge.
- Mouse, wheel and refresh positions outside the 16-bit range now stop
  at the nearest edge instead of wrapping, so dragging past the window's
  left edge no longer moves the remote pointer to the far right.
- After a resize, the session's size is the one the display channel
  requests: an even width and sides of 200 to 8192 pixels. A monitor
  layout with screens left of or above the primary now spans its full
  width and height, and `ResizeMulti` no longer changes the caller's
  monitors.
- A connection attempt that fails during a reconnect, and a failed
  reconnect-based resize, now close their network connection instead of
  leaving it open. The TLS handshake gives up after 10 seconds, like
  opening the TCP connection, instead of waiting for a silent server.
  `VerifyPeerCertificate` now runs through Go's `VerifyConnection`, which
  TLS session resumption cannot skip.
- Static virtual channel messages can no longer grow past the length
  their first chunk declares, and the 256 MiB limit on unfinished
  messages now counts the lengths they declare rather than the bytes
  received so far.
  Slow-path PDUs that use unsupported bulk compression are dropped
  instead of being read as plain data, and a fragmented fast-path update
  whose last fragment passes 64 MiB is dropped. Connection finalization
  no longer reads an error code from such a PDU and fails on it.
- A reconnect now closes the redirected USB devices and stops the USB
  hotplug monitor before the new connection opens them again, as closing
  the client already did. Before, the previous connection's USB handler
  kept them open.
- The CLI's profiling server on `localhost:6060` now answers only
  requests addressed to a loopback name, so a web page cannot read it
  through DNS rebinding, and no longer serves `/debug/pprof/cmdline`,
  which showed a password given with `-pass`. Both it and the web
  viewer's server limit the time to read request headers.
- A server can no longer crash the client or exhaust its memory with the
  certificate it sends for Standard RDP Security or licensing: an RSA key
  whose modulus length wraps 32 bits, whose bit length is longer than its
  modulus, or whose modulus is zero, an X.509 certificate length of 2 GiB
  or more on 32-bit builds, or a server random shorter than 32 bytes. The
  Client Info PDU refuses a domain, user name or password too long for
  its 16-bit length fields instead of sending wrapped lengths.
- Replaced `build.sh` with a [justfile](justfile): `just` lists the build,
  run, test, lint and smoke-test commands. Builds go to
  `bin/<os>-<arch>/` and keep their debug information; `just package`
  writes the stripped release builds to `dist/` as `build.sh all` did.
  The repository now carries its own [golangci-lint configuration](.golangci.yml).
- The form and NLA smoke tests now start the client in a private directory
  with an empty profile. A local `gopher-rdp.conf` could previously change
  the test settings or cause the client to truncate an existing log.
- NLA refuses a user name, domain or server name whose UTF-16 form
  passes 65,535 bytes, and an NT response that a server's TargetInfo
  makes that long, instead of sending an NTLM message whose lengths
  wrapped around. 32-bit builds now read a server's error code in the
  same encodings as 64-bit builds.
- The CLI writes its CPU and memory profiles also when it exits with an
  error. It refuses `-depth`, `-desktop-scale` and `-device-scale` values
  outside 0–65535 and audio sample rates that are negative or past 32
  bits, which it used to wrap around, and a `-gui` size whose desktop
  does not fit 16 bits.
- A license request now gives the client's own name, `gopher-rdp`, as
  its machine name, the same name the client gives at connection, instead
  of the first 15 bytes of the server's host name.
- `Client.Close` now cancels automatic reconnects and reconnects for
  resize, including during the retry delay, dialing and session setup.
  Previously the client could connect again after the application closed it.
- A certificate refusal now stops TLS and CredSSP probes, including
  fallback to TLS alone. Automatic recovery stops on certificate or
  credential refusal, a server disconnect or a redirect. The caller
  receives the original reason, including the target of a redirect.
  `SingleAuthAttempt` also stops recovery if NLA fails after sending
  credentials.
- With `RequireNLA`, the Client Info PDU that follows CredSSP leaves out
  the password and no longer requests automatic logon, so the password
  goes only through CredSSP, as the option promises. It used to send a
  second copy inside TLS.
- Added `Client.SessionDone()` for applications waiting through reconnects.
  `Client.Done()` still reports each lost connection. A second drop during
  recovery now starts another retry cycle. Failed attempts release their
  devices before the next retry. A failed initial dial ends the session,
  so callers need a new client to try again.
- A server's license request can no longer crash the client. A scope
  count larger than the message can hold is refused before memory is
  reserved for it; 2^32-1 scopes used to end the process. Company and
  product name lengths from 2^31 up are refused on 32-bit builds instead
  of panicking. The licensing encoders refuse blobs and messages too long
  for their 16-bit length fields instead of wrapping the length.
- The full licensing exchange, which a server with RD Licensing starts,
  now sends what MS-RDPELE specifies. The platform challenge is answered
  with a PLATFORM_CHALLENGE_RESPONSE_DATA structure instead of the bare
  challenge, the user and machine names go in their own blob types, and
  the platform ID is `0x04010000` instead of `0x04000401`. These match
  the specification's examples and FreeRDP but have not been tried
  against a Windows license server. Servers that need no license, such
  as Windows 11, are unaffected.
- A pointer update can no longer make the client reserve gigabytes.
  Color and new pointers wider or taller than 96 pixels, and large
  pointers past 384, the most MS-RDPBCGR allows, are refused before any
  pixel memory is reserved; a 65535×65535 pointer of a few bytes used to
  ask for 17 GB. On 32-bit builds, large pointer mask lengths from 2^31
  up are refused instead of panicking. `pointer.PointerUpdate` is now
  `pointer.Update`.
- The client core data's legacy `postBeta2ColorDepth` now holds the
  MS-RDPBCGR values: 16 bits used to be sent as 15-bit (`0xCA02`) and 24
  or 32 bits as 16-bit (`0xCA03`). Servers must ignore the field when
  `highColorDepth` is present, as it always is, so sessions are not
  expected to change. The `mcs.ColorDepthRNS_UD_COLOR_*` constants are
  now `ColorDepth4BPP` to `ColorDepth24BPP`, with `ColorDepth15BPP` added.
- Camera redirection keeps at most 32 sample requests waiting for a
  frame and drops further ones. Each waiting request holds a goroutine,
  so a server that kept asking while the browser sent no frames could
  add goroutines without limit until the session ended.
- USB redirection now gives a device only the data of an OUT transfer.
  Bulk, interrupt, control and isochronous writes used to start with the
  request's 4-byte `OutputBufferSize`, which MS-RDPEUSB places between
  the URB and the data. SET_DESCRIPTOR requests are now sent as
  SET_DESCRIPTOR instead of GET_DESCRIPTOR. Both follow the
  specification and its examples but have not been tried with a live
  device.
- Isochronous transfer results now always carry the packet count and
  list each packet's offset, length and status in that order. On Linux,
  where isochronous transfers are not supported, the failure result used
  to leave the count out.
- A server's USB requests can no longer make the client reserve
  gigabytes or crash it. Control transfers are limited to 65,535 bytes,
  and bulk and interrupt transfers to the 4 MiB the client advertises,
  before any buffer is reserved; a request could ask for 4 GiB.
  Configurations whose result would pass 65,535 bytes, interfaces with
  more than 255 pipes and interface counts the message cannot hold are
  refused before they reach the device; 2^32-1 interfaces used to end
  the process. On 32-bit builds, URB lengths and pipe and packet counts
  from 2^31 up are refused instead of panicking.
- On Linux, a sysfs bus or device number outside 0 to 255 no longer
  wraps to another device's address, such as bus 300 to bus 44. A device
  that lists more endpoints than its interface descriptor counts no
  longer makes the client write past the interface result.
- A server can no longer crash the client with a printer cache message
  whose field lengths add up past 32 bits, which any server could send
  whether or not a printer was redirected. A printer's cached
  configuration now goes to the printer announced on the message's port
  instead of whichever printer came first, and devices are announced in
  device ID order, so each printer keeps its `PRNn` port from session to
  session.
- Drive redirection follows MS-RDPEFS more closely. A rename no longer
  replaces an existing file unless the server asks it to. Directory
  searches treat only `*` and `?` as wildcards, so a name holding
  brackets is found by its own name. Replies to failed requests carry
  their Length and padding fields, and set information replies repeat
  the request's Length, as the specification requires. Opening a file as
  a directory answers `STATUS_NOT_A_DIRECTORY`, reading a directory
  `STATUS_INVALID_DEVICE_REQUEST` instead of end of file, and offsets and
  sizes from 2^63 up are refused.
- Drive file creation follows each disposition's meaning: overwriting a
  missing file fails, overwrite-if and supersede report a new file as
  created, open-if opens an existing read-only file instead of failing,
  and supersede empties the file instead of deleting it first. A
  read-only drive opens files for reading only. File times outside the
  years 1678 to 2262 are no longer garbled. These changes follow the
  specification and FreeRDP but have not been tried against Windows.
- A server can no longer crash the client through a redirected serial or
  parallel port. A read length near 4 GiB wrapped around and panicked,
  ending the client, and a control request whose input length wrapped
  panicked too. Port reads are limited to 16 MiB, refused before any
  buffer is reserved, and no longer hold up other devices' requests
  while a parallel port waits for data. Closing the session now closes
  open ports.
- Serial ports on Linux now take the baud rate the server sets. The
  client wrote it to fields of Go's terminal settings that the kernel
  does not read, so the port stayed at its old speed and always reported
  9600. Setting DTR, RTS, break, XON/XOFF or a purge now reports failure
  when the port refuses it, and failed reads and writes keep their reply
  fields. On Windows, the special characters of SET_CHARS went to the
  wrong fields of the port settings; this fix has not been tried on
  Windows.
- Printer redirection keeps at most 512 MiB of print data in memory
  across open jobs. A job that would pass it fails with a disk-full
  status and is dropped, instead of a server filling the client's
  memory. An IPP submission gives up after 60 seconds instead of holding
  up every redirected device while the IPP server does not answer, and
  an attribute too long for IPP stops the submission instead of sending
  a malformed request. Failed print requests keep their reply fields.
- Smart card redirection on Linux and macOS works with current pcscd. The
  client announced pcsc-lite's protocol 4.0, so pcscd 2.5.5 never sent
  the reader states a status change wait reads first, and every wait
  hung. It now announces 4.4 and reports no smart card service when
  pcscd refuses it. A wait also ends when its timeout passes, when the
  server cancels it and when the session closes, where before only a
  reader event ended it, and an event for another reader no longer ends
  it early. This was tested against pcscd 2.5.5 without a reader.
- Closing the session now closes the smart card backend, which releases
  the contexts and card handles the server opened; before, they could
  stay open until the client exited, keeping a card the server held
  exclusively locked after a reconnect. Applications that pass their own
  backend to `AddSmartcard` hand it over: the handler closes it. At most
  32 calls that wait on a reader run at once; more fail with
  `SCARD_E_SERVER_TOO_BUSY`.
- Smart card replies follow MS-RDPESC more closely. A failed call
  returns its whole reply with every other field zero, as the
  specification requires, instead of only its return code. A call that
  asks only for a length gets it, and one whose buffer is too small gets
  `SCARD_E_INSUFFICIENT_BUFFER`. Reader names end at their first null. A
  server can no longer crash a 32-bit client with a smart card length of
  2 GiB or more. On Windows, listing readers no longer passes the
  server's UTF-16 reader groups to `SCardListReadersA`, and a Transmit
  without a command no longer panics; these Windows fixes have not been
  tried on Windows.
- The desktop viewer sends a character outside the Basic Multilingual
  Plane, such as most emoji, as its UTF-16 surrogate pair in Unicode
  keyboard mode, instead of only its low 16 bits. In the multi-monitor
  viewer, dragging past a window's left or top edge takes the remote
  pointer to that edge, or onto the monitor beside it, instead of to the
  far side of the desktop, and the windows' lines in a `-log-file` are no
  longer overwritten by the CLI's. Applications that call
  `gui.RunMulti` pass it the file the windows log to, or nil for stderr.
- Automatic reconnection waits longer between attempts: up to a second
  before the first and up to twice as long before each later one, at most
  30 seconds, instead of three seconds before every attempt. The CLI now
  stops after 10 attempts by default; `-reconnect-attempts 0` keeps
  retrying without limit. It prints a line before each attempt with its
  number, the limit, the wait and the last error. Applications get the
  same details from the new `OnReconnectAttempt` callback, and the error
  that ends an exhausted recovery now wraps the last attempt's error
  besides `ErrReconnectFailed`.
- A multi-monitor session keeps its current layout when it reconnects.
  `ResizeMulti`, which the multi-monitor web and desktop viewers call as
  monitors attach or resize, changed only the desktop size, so a
  reconnect went back to the layout the session started with. On a
  server without the display channel, where a multi-monitor resize
  reconnects at once, the new layout was lost. `ResizeMulti` now also
  stores the layout in `Options.Monitors`.
- A single-display web viewer tab stays open when the RDP connection
  drops and shows “Reconnecting...” while the client retries, then
  redraws the desktop. Before, the tab and the CLI's web server closed at
  the first drop, and the retries were lost. In `-web` mode the terminal
  now prints the lost connection, each attempt, the recovery and the
  server's final reason, instead of always `Disconnected (web viewer
  closed)`. Applications that call `web.NewAutoWebHandler` pass a
  function that sees the client before it connects, or nil.
- The client's clipboard, audio input, camera, resize and EGFX surface
  dump methods no longer race with a reconnect replacing the channel
  handlers they use, or with the server opening the display or graphics
  channel. The race detector found it when a browser monitor attached
  during a reconnect.
- Multi-display web viewer tabs stay attached when the RDP connection
  drops. They show “Reconnecting...” while the client retries, then
  redraw, and the reconnect keeps the layout the tabs set. Before, every
  tab and the CLI's web server closed at the first drop. The CLI prints
  the session's connection lines and final reason in this mode too.
  Applications that call `web.NewDispatcher` pass a function that sees
  the client before it connects, or nil.
- Clipboard sharing offers the remote session only what was copied
  locally. Before, every announcement named text and an image, so a
  paste could return an image or text copied earlier, and pasting right
  after connecting failed. A new copy now replaces the previous one, the
  announcement waits until the server's clipboard channel is ready, and
  a reconnect keeps the copied data and `SetClipboardEnabled(false)`.
  When the remote session copies text and an image, the desktop viewer
  now puts the text on the local clipboard instead of replacing it with
  the image. The browser and multi-monitor viewers no longer fetch
  images they cannot use, and the multi-monitor viewer writes the local
  clipboard once instead of once per window.
- A 32-bit bitmap copied in the remote session no longer arrives fully
  transparent. Its fourth byte counts as alpha only when the bitmap
  declares an alpha mask or some pixel sets it, and bitfield masks now
  place the colors instead of being assumed. Received clipboard text ends
  at its first NUL, a reply nobody asked for is dropped, and reading the
  local clipboard keeps the trailing line breaks of the copied text.
- The web viewer no longer leaves keys or mouse buttons held in the
  session. Switching away from the tab, as Alt+Tab does, used to leave a
  held Ctrl or Alt down, and releasing a button outside the page left the
  drag running. The page now releases what it holds when it loses focus,
  and keeps the pointer captured during a drag. A drag's moves no longer
  carry the button flag, which the protocol defines as the button's
  release. `just test-browser` runs the page in headless Chromium.
- In scancode mode both viewers send the key left of Z on ISO keyboards,
  which types `<`, `>` and `|` on Slovenian, German and other European
  layouts, and the Pause key; the browser viewer also sends the extra
  keys of Brazilian and Japanese keyboards. Before, those keys did
  nothing. The new `SendPause` sends Pause as a keyboard does, Ctrl with
  the 0xE1 prefix and Num Lock.
- Both viewers give the session the local Caps Lock and Num Lock states,
  and the browser viewer also Scroll Lock, after each connection and
  reconnect and when the window or tab regains the focus after they
  changed. Before, every session started with them all off, so the
  numpad moved the cursor instead of typing digits. The new
  `SendLockKeys` sends the states.
- In Unicode mode the desktop viewer sends keys pressed with Ctrl, Left
  Alt or the Windows key as keys, as the browser viewer does, so
  shortcuts such as Ctrl+C, Ctrl+Z and Alt+F reach the session. Before,
  only the modifier went. Right Alt, AltGr on many layouts, still types
  characters.
- Both viewers send Pause pressed with Ctrl as Break, the extended
  scancode 0x46, as a keyboard does; Windows consoles stop a command on
  Ctrl+Break. Before, it went as Pause.
- Wheel scrolling goes in proportion: the client sends each wheel click
  as its own event of 120 units, where a flick of three or more clicks
  used to go as about two, and both viewers keep a touchpad's fractions
  of a click until they make one, where each used to scroll a whole
  click. The browser viewer counts a click as 100 pixels or 3 lines,
  whatever unit the browser reports.
- Horizontal scrolling goes the right way in both viewers; it used to be
  reversed.
- Both viewers send the mouse's back and forward buttons to the session
  when its server supports them, and the browser viewer's page no longer
  goes back in the browser's history on the back button. Before, the
  session never got either button. The new `SendMouseX` sends them as
  extended mouse events and returns `ErrNotSupported` for a server whose
  input capabilities leave them out; the client announces them in its
  own.
- Sideways wheel turns go only to a server whose input capabilities
  announce horizontal wheel events, which the client now announces in
  its own; for any other server `SendMouseWheel` returns
  `ErrNotSupported`, which both viewers drop. Before, every server got
  them.
- In Unicode mode the browser viewer sends emoji typed from the keyboard,
  characters composed with dead keys, input methods' text and text from
  mobile keyboards. Before, it dropped them all.
- Text copied locally reaches the session reliably: the paste key now
  waits until the server has taken the clipboard offer, at most a quarter
  of a second, instead of racing it. The desktop viewer offers a changed
  local clipboard when its window gains the focus, so menu pastes in the
  session work, and both viewers no longer re-offer unchanged text on
  Ctrl+V, which replaced files and formatted text copied in the session.
  The single-window viewer offers the text and image of one copy
  together instead of only the image.
- On Wayland the desktop viewer offers remote text as `text/plain` and
  reads only text from `wl-paste`, needs both `wl-copy` and `wl-paste`,
  and logs a warning when no clipboard helper is installed.
- Copies made in the session reach the local clipboard again after a
  Windows lock screen, UAC prompt or clipboard process restart: the
  client forgets the request the restarted process will not answer, and
  gives up on any request unanswered for 30 seconds. Before, one lost
  request held every later copy back for the rest of the session. A
  local copy also drops remote data still on its way, so that it cannot
  overwrite the newer copy.
- Text copied in the session before the desktop viewer connected reaches
  the local clipboard: the client keeps a copy the session reports before
  `OnClipboardUpdate` is set, which the desktop viewers set once
  connected, and reports it when the callback is set.
- On a high-DPI screen the browser viewer's pointer points where it
  shows: the page gave the browser the hotspot divided by the device
  pixel ratio, so an I-beam or crosshair clicked up and left of its
  centre. When pointer updates queue up behind a slow connection, the
  page now ends on the session's newest pointer instead of dropping it.
- The client reads slow-path pointer updates by the message types
  MS-RDPBCGR gives them. It swapped the system and position types and
  the cached and new pointer types, so with a server that sends
  pointers outside fast-path output the session showed the wrong
  pointer or none, and a pointer the server moved became the default
  arrow, or vanished at the top left corner. Windows and xrdp use
  fast-path output.
  `protocol/pointer` no longer copies the fast-path update codes
  (`UpdatePtr*`); use package `fastpath`'s.
- Pointers with an alpha channel keep their transparent pixels
  transparent in both viewers. The client drew a 32-bit pointer's
  pixels whose alpha is 0 as opaque, so xrdp sessions showed a black
  square around cursors with alpha. A 32-bit pointer without any alpha
  still shows its pixels opaque, as before.
- The desktop viewers show the system pointer over the “Disconnected”
  notice. Before, after the session had shown its own pointer, the
  pointer stayed hidden in the window until the session was back.
- KRDP's pointer shows whole in both viewers. KRDP sends its pointers
  without an AND mask, which the client read as if every AND bit were
  set, so every pixel came out transparent: the browser viewer showed
  no pointer, and the desktop viewers only its white parts. They gave
  Ebitengine straight-alpha pixels, which it reads as premultiplied, so
  a transparent pixel's colour still showed, and half-transparent
  coloured pixels came out too bright.
- The client drops a pointer shape whose cache index is past the 20
  entries it gives the server for its pointer caches, now
  `caps.PointerCacheSize`. Before, a server could make a multi-monitor
  viewer's windows keep one pointer image for each of 65,536 indexes.
  `OnPointer` now says that a cached pointer comes as the update its
  shape came in, and the single-window viewer reuses that update's image
  instead of making a new one each time.
- All the updates of a fast-path packet now come between one
  `OnBeginPaint` and one `OnEndPaint`. In a packet with more than one
  bitmap or order update, the first update ended the packet's paint and
  each later one made its own, so the browser viewer sent the packet as
  several frames and the desktop viewers could show it half drawn.
- The multi-monitor web handler closes the landing page's control
  connection when the session ends, by its disconnect link, a logoff or
  `Dispatcher.Close`. Before, an application serving it kept the
  connection and its handler until the page left. The command-line
  viewer exits when its session ends, so it was not affected.
- `Connect` gives up when the whole connection setup takes longer than
  a minute, and each automatic reconnect attempt gets a minute of its
  own. Only dialing and the TLS handshake had limits, so a server that
  went quiet during X.224 negotiation, CredSSP, MCS, licensing or
  finalization kept `Connect`, or a reconnect, waiting until the server
  closed the connection.
- The command-line client refuses a `-log-file`, `-cpu-profile` or
  `-mem-profile` that is the config file it read, however the path is
  spelled, including through a link. Before, such a mistyped output
  emptied the config or replaced it with log lines or profile data, even
  when startup then failed.
- Closing the graphics pipeline's dynamic channel stops its worker and
  drops its handler, and a second graphics channel stops the first
  one's. Before, each channel the server closed or replaced left a
  goroutine holding its graphics state until the session ended, and the
  replaced channel's data went to the new handler. `egfx.Handler.Close`
  now waits for an acknowledgement being written and writes no queued
  one after it returns, so an old acknowledgement cannot reach a channel
  that reuses the ID.
- Closing the display control channel drops its handler. A `Resize`
  afterwards queues during the first five seconds of a session; later,
  and for `ResizeMulti`, the client resizes by reconnecting, as without
  display control. Before, the client kept sending layouts on the closed
  channel's ID, and once the server gave that ID to another channel, such
  as ECHO, a resize wrote its layout there and reported success. The new
  `dvc.Handler.SendOn` sends only while a channel still owns its ID and
  returns `dvc.ErrChannelClosed` otherwise.
- Closing a camera device channel ends the sample requests waiting on
  it and, when that channel was streaming, stops capture and drops the
  frames queued for it. Before, a request outlived its channel and took
  the first frame after the server reopened the camera, so the new
  request got only the second. Closing another device channel leaves
  capture running. `rdpecam.Handler.DevChannelClosed` replaces
  `RemoveDevSendFn`, and the device channel sends through
  `dvc.Handler.SendOn`.
- Drawing the server sends between the client's Font List and its Font
  Map stays on screen. The client threw away slow-path updates in that
  interval, and drew fast-path ones into no framebuffer, since it made
  the framebuffer only once finalization had ended, so the first screen
  could stay black until the server redrew it. The framebuffer and the
  drawing caches now exist before finalization, and slow-path updates in
  it are handled as on an active desktop, also in a reactivation and a
  reconnect. Drawing callbacks can therefore run before `Connect`
  returns.
- A redirected serial port follows the read and write timeouts the
  server sets: a read ends when its total limit or the gap between bytes
  passes, with `STATUS_TIMEOUT` and the bytes that arrived, returns at
  once in the immediate mode, or on its first byte in the mode that asks
  for that, and a write ends at its limit. Before, the client stored the
  timeouts and ignored them, so a read could wait indefinitely or return
  early. A short buffer, or a read interval, multiplier and constant all
  set to `MAXULONG`, is refused with `STATUS_INVALID_PARAMETER`. On
  Windows the serial driver applies the timeouts; that path has only been
  compiled.
- A redirected serial or parallel port whose device stops taking data
  no longer holds up the session. Its writes wait in order in a queue of
  their own, with their own copy of the data, while the session's other
  requests are answered. Closing the port or the session ends the write
  in progress, and the writes still waiting are answered with
  `STATUS_CANCELLED`, even when the port opens again before they come
  up. More than 64 waiting writes, or more than 1 MiB of waiting data,
  is refused with `STATUS_INSUFFICIENT_RESOURCES`. An immediate
  character goes ahead of the waiting writes. On Linux and macOS a
  parallel port now waits in Go's poller when its device allows it, so
  that closing the port ends a write; on Windows the client cancels the
  port's pending I/O before closing it, which has only been compiled.
- Packets the server sends during a reactivation, such as the one a
  resize through display control starts, now count for the heartbeat.
  The client read them without resetting its clock, so a reactivation
  that took longer than the heartbeat timeout ended the session, or
  started a reconnect, just after it completed.
- The client takes the desktop size the server gives in its Demand
  Active: Confirm Active echoes it, the framebuffer takes it before the
  server draws, and `OnResize` reports it, after connecting when it
  differs from the size requested, and after each reactivation. Before,
  the client kept the size it asked for, and a reactivation reported a
  resize before reading the server's reply, also when that reply never
  came, so a refresh a viewer asked for went to the old share. With the
  graphics pipeline open, its ResetGraphics still sets the size.
- `Close` no longer holds its lock while it closes the connection, logs
  and stops the channel handlers. A logger or a callback that closing
  runs, such as a camera's stop callback, can now call `Done` or
  `Close` instead of waiting for ever.
- A connection that the heartbeat declares lost delivers nothing more.
  Its socket closes before `OnReconnecting` is called, and a packet it
  already read or buffered is dropped; before, its reader kept drawing
  until the first retry, after the viewer had cleared its screen.
- A batch of display updates ends with the `OnEndPaint` callback that
  was set with its `OnBeginPaint` callback, even if either is replaced
  during the batch. A viewer that took a lock in one and released it in
  the other could keep it locked or release one it never took. The new
  `OnPaint` sets both together, and the desktop and browser viewers use
  it.
- Reading the screen from a viewer while the client reconnects no longer
  races with the reconnect clearing it. `FramebufferDims` and the
  top-down copies see the whole old screen or none.
- The display channel gets the latest resize requested before it was
  ready. A request made as its capabilities arrived could be dropped,
  and a queued layout went out instead of a later single size.
  `Resize` now also replaces a layout saved by `ResizeMulti`, so a
  reconnect no longer announces the old monitors.
- The desktop viewer shows the current connection's screen when it
  opens, after a reactivation and after a reconnect, without waiting for
  the server to draw again. It replaced the screen with black once a
  reactivation had finished, after the server had already drawn the new
  desktop, and after a reconnect kept showing the previous session's
  picture, at its old size when the new one had another. When the
  window opens after drawing over the graphics pipeline, it shows that
  drawing at once.
- The desktop viewer shows ordinary bitmap updates after the graphics
  pipeline has drawn. Once the graphics channel had drawn anything, the
  window stopped copying the framebuffer, so updates after the channel
  closed, or between its frames, waited for a manual refresh or a
  reconnect. It now copies the framebuffer after each batch with
  ordinary updates, and leaves the screen alone after one with none,
  such as a pointer change.
- The desktop viewer notices a session that ended or lost its
  connection before the window attached, as when the connection form
  hands over a session that has just dropped. The window stayed marked
  connected, so it could take the keyboard grab, and stayed open after
  a logoff. It now shows such a session disconnected, closes after a
  logoff, and is connected again once a recovery in progress completes.
- The client draws bitmap updates and drawing orders into its
  framebuffer whether or not an `OnBitmap` callback is set. Before, it
  skipped them without one, so a viewer that set its callbacks after
  `Connect`, as every bundled viewer does, lost what the server drew
  in between, and the desktop window could start black. Text drawn
  later from a glyph or fragment those orders stored came out wrong,
  and a program that only read `FramebufferTopDown` got black frames. A
  client with no callback now decodes every update it receives, as
  viewers and the graphics pipeline already did: about 6 to 9 µs for a
  64×64 uncompressed tile in the existing benchmarks.
- A pointer callback set after `Connect` gets the session's current
  pointer at once. `OnPointer` calls it before returning, on the
  goroutine that set it, and holds updates that arrive meanwhile until
  that call returns. Before, a viewer that attached late showed the
  system pointer until the server next changed it, even when the
  session had hidden the pointer or set a shape. A reconnect now gives
  the new connection the default pointer until its server shows
  another, so the desktop window no longer keeps the old session's
  hidden pointer. Code that sets `OnPointer` again to wait for the next
  update gets the current pointer first.
- `NewClient` refuses a `HeartbeatTimeout` under two nanoseconds, whose
  half, the keep-alive interval, is zero: both heartbeat workers
  panicked creating their tickers, which ended the program. It also
  refuses a negative timeout, which used to turn the heartbeat off as 0
  does. The CLI refuses a negative `-heartbeat` and one too large for a
  duration, which overflowed to a negative timeout before.
- A reconnect draws at the requested color depth until the new server
  gives one. The client kept the depth the previous connection agreed,
  so when the new server's offer left it out, colors came out wrong:
  an opaque rectangle the old session drew at 16 bpp stayed 16-bit on a
  connection that a fresh client would draw at 32.
- Fixed stale pixels after a failed compressed update. The client now
  drops interrupted fast-path bitmaps, checks compressed Share Data
  lengths and honors MPPC history flushes even on raw packets. After a
  decoding error, MPPC waits for a flush before accepting compressed
  data again. Long runs of literal bytes decode faster.
- The graphics channel now checks the RDP 8.0 package on every ZGFX
  segment. After a decompression error, graphics updates on that
  channel stop until a new channel opens. This prevents a later
  command from replaying part of the rejected message.
- A browser tab that connects to a server choosing another desktop size
  takes that size before its first frame and asks for a redraw of the
  whole desktop. It kept the size it asked for, so the server drew past
  its canvas.
- The multi-monitor browser viewer no longer hangs while its first tab
  connects. It held its lock during the connection, and a callback the
  client made meanwhile, such as drawing that arrived before the Font
  Map or a desktop size the server chose, waited for that lock.
- `just test-xrdp` tests the client against xrdp in a Docker image built
  from the repository, checking what the server's X session received.
  The compatibility guide records what works against xrdp and that it
  offers no NLA.
- `just test-xrdp` also runs the browser viewer in headless Chromium and
  the desktop viewer on Xvfb against xrdp, and needs xclip for the
  desktop viewer's clipboard. The compatibility guide records what xrdp
  loses: the lock keys the desktop viewer gives as it connects,
  characters outside the US layout in Unicode mode, and its clipboard
  for a new connection.
- Canceling the initial connection now releases redirected drives and
  other channel resources before `Connect` returns. A second `Connect`
  during setup, an active session or recovery returns
  `ErrAlreadyConnected` and leaves the original connection alone.
- Resizing during reactivation now keeps `OnResize`, the framebuffer and
  the size reported to the server in agreement. A reconnect still
  requests the viewer's latest layout.
- A pending resize can no longer disconnect a replacement session
  before its own five-second wait for display control ends. If the
  channel changes during a resize, only the current channel sends
  the queued layout.
- Invalid monitor layouts no longer displace a queued resize or force
  a reconnect. The client checks the server's monitor count and pixel
  limit for single, scaled and multi-monitor requests. If sending a
  queued request fails, the client keeps the previous layout for
  reconnect and reports the error through `OnResizeError`.
- The desktop broker resumes forwarding updates to all monitors when
  a resize request fails.
- Initial monitor layouts now allow up to 16 monitors and a combined
  desktop of 200 to 32,766 pixels on each axis. The client rejects
  invalid layouts before sending Connect Initial. The CLI checks
  `-display` before allocating the monitor list.
- Connection setup now reports an error if the channel list is too
  large to encode. Previously the request could omit the list.
- The client sends a multi-monitor layout only when the current server
  advertises extended client data support. Otherwise setup returns
  `ErrNotSupported` and automatic recovery stops. Single-monitor
  connections still work without this flag.
- The client rejects unexpected negotiation record types in an X.224
  confirmation. A confirmation without the optional record remains valid.
- The desktop viewers keep the session at the window's size when a resize
  is undone, repeated or refused. After F11 they request the size the
  window gets, which a tiling window manager may choose, not the expected
  one.
- The desktop viewers request a new session size when only the display
  scale changes, as when a window moves to another monitor.
- The web viewer keeps its picture and pointer positions while a resize is
  pending or after the server refuses it. A window resized during a
  reconnect gets its size once the session is back, and a change of only
  the display scale also requests a new size.
- Each tab of a multi-display web session gets the size of its own
  display after a resize, not the whole desktop's, and its pointer stays
  on that display. Tabs move only once the server confirms a layout.
- Monitor windows of the desktop viewer all draw again right after a
  resize, also one that reconnects. They take a new size only once the
  session has it, and keep a resize made during a reconnect until the
  session is back.
- Monitors of a multi-display session stay adjacent at odd or very small
  sizes, in both viewers. Each window or tab uses the size the session
  can have: an even width and sides of at least 200 pixels. `-gui` with
  `-display` refuses sides above 8192 pixels.
- Desktop viewer windows can be resized by dragging their edges in KDE
  Plasma again. Since the update to Ebitengine 2.10 they jumped back to
  their old size.
- Leaving fullscreen with F11 gives a desktop viewer window back the size
  it had before, not its initial size. On a desktop with a small second
  screen the window could come back too low.
- The desktop viewer decodes H.264 when OpenH264 is installed on Linux or
  macOS. `-no-avc` turns it off. Library users can supply a decoder with
  `Options.NewH264Decoder`.
- A shared folder is left unchanged when the server has too many files
  open in it. The refused request could empty an existing file or leave a
  new file or folder behind.
- Deleting or renaming a file in a shared folder no longer affects a
  different file that has taken its name. Open files follow a rename of
  the file or its folder by the server and report their own size. If a
  local program moved or replaced the file, the request is refused.
- A saved print job no longer replaces another job or file with the same
  name. Two sessions could overwrite each other's jobs.
- The client tells the server that a print job failed when it was neither
  saved nor accepted by the IPP printer. Previously it always reported
  success.
- IPP printing checks the printer's reply. A job the printer refused, and
  an empty, incomplete or unrelated reply, counted as printed before.
- A slow or unreachable printer no longer freezes the session for up to 60
  seconds. Each printer delivers its jobs in the background, in order.
  Ending the session stops a submission and drops unfinished jobs.
- `ipp://` printer addresses without a port use port 631, not 80, and
  `ipps://` addresses work.
- A print job that is missing data fails and is dropped. Previously the
  client saved and printed it with a gap.
- Shared folders honor exclusive opens. A program on the remote computer
  that opens a file for itself, or only lets others read it, no longer has
  another one writing to it.
- Shared folders keep track of file locks and refuse conflicting ones.
  Every lock used to succeed, so two programs on the remote computer could
  both hold the same part of a file. A program can also wait for a lock.
- Creating a file from Windows Explorer's New menu in a shared folder no
  longer reports error 0x80070032 ("The request is not supported").
- Canceling a serial port read or write on Linux no longer discards
  received or unsent data, unless the remote program asks for that too.
  The canceled requests now end with `STATUS_CANCELLED`. A read used to
  keep waiting and take the next byte.
- The desktop viewers send a shortcut in the right order when its keys go
  down or up at almost the same moment. Ctrl+C could type a letter, and
  Ctrl+Pause always sent Break before Ctrl.
- The desktop viewers no longer lose a very quick key tap, of which only
  the release reached the session. The connection form also takes quick
  taps of Backspace, Tab, Enter, Escape and the other editing keys.
- The web viewer's messages, display list and disconnect page look like
  the desktop viewer's dialogs. While the client reconnects and after the
  session ends, a tab keeps the last picture, dimmed, behind the message
  instead of turning black, and the message says whether the session ended
  or only that page lost it.
- The web viewer shows the progress of a reconnect: the attempt, a
  countdown and the last error, with a Cancel button that ends the
  session. It says why a session ended or why the first connection
  failed, which only the terminal did. A quick reconnect, as for a resize
  on some servers, no longer flashes a message.
- The web viewer offers Retry when it cannot connect, when the last
  reconnect attempt fails and after Cancel. It therefore keeps running
  until you close its page; `-exit-on-disconnect` stops it at once, as
  before. It exits with code 1 if its last session was lost or could not
  start. Go programs opt in with `web.AllowRetry`, and `web.OnConnectFailure`
  reports why a viewer could not connect.
- The desktop viewer's dialog offers Retry too, when the connection is
  lost for good and after Cancel. It connects again in the same window.
  Go programs opt in with `gui.AllowRetry`.
- Multi-monitor windows show the same dialog as a single window, with the
  progress of a reconnect, Cancel, the reason a session ended and Retry.
  The primary window has it and the others dim. They used to show nothing
  during a reconnect and to close when the session ended; now they stay
  open until you close the dialog.
- The desktop viewer plays sound again after the server closed it and
  started another one, which stayed silent.
- A single-display web viewer whose first connection fails no longer keeps
  running without a way to connect, and closing a tab no longer ends the
  session of a second tab that took it over.
- Added the library option `RequireTLS`, which refuses servers that offer
  only the old security mode without TLS and keeps NLA optional. Setting
  `VerifyPeerCertificate` now turns it on: such a server could skip the
  certificate check and receive the password encrypted with its own key.
  Applications with a verifier no longer connect to servers without TLS.
- The client ends the connection when the server received another security
  request than the client sent, which can mean that someone on the way
  removed NLA from it. The error matches `ErrSecurityRequestChanged`.
- Shared folders refuse a request that arrives with part of its data
  missing, and leave the file alone. A write saved what had arrived and
  reported success, and a request to cancel a deletion could delete the
  file instead.
- Serial and parallel ports refuse a write that arrives with part of its
  data missing. They sent the device what had arrived.
- The client no longer tells servers that it decodes the original RemoteFX
  codec, which it does not. A FreeRDP shadow server then used it when
  H.264 was off and the desktop size differed from its screen, and the
  picture stayed black. RemoteFX Progressive is not affected.
- The single-display web viewer shows AVC444 video correctly. It skipped
  the second picture of each update, which later ones refer to, so blocks
  and colours were wrong and most pictures were lost. Without WebGL it
  also converted a whole picture again for every changed area and fell
  behind.
- A browser tab that joins a running session starts with the picture that
  the client already has, and H.264 begins anew for it. Before, it relied on
  a redraw that KRDP ignores, so a program that passed a connected client to
  `NewWebHandler` could show a black or incomplete picture until something
  changed, and never got H.264. This also applies to a second tab and to
  the tabs of several monitors.
- `-stats 10s` prints how many bytes the session received, by what they
  carried, and how long frames took to be drawn and shown. In the library,
  `Client.Stats` returns the same figures, and a viewer reports its frames
  with `TimeShownFrames`, `FrameStart` and `FrameShown`.
- The web viewer draws H.264 with less processor time where the browser has
  WebGL: decoded pictures go to the graphics card once and are no longer read
  back. With a moving desktop of 1280×1024, WebKitGTK took 33% of a core in
  place of 55%, and Chromium 34% in place of 48%.
- The web viewer draws again when the browser restores WebGL after a crash or
  reset of the graphics driver. The page stayed black.
- The web viewer shows H.264 in WebKitGTK, which failed on every picture. The
  page now gives browsers the stream with a description and with lengths in
  place of start codes.
- The web viewer's page decodes a small picture before it asks for H.264,
  since a browser can say that it supports a stream and then fail on it. The
  page does this in the background and connects
  without waiting for a slow answer: the first decoder can take many seconds.
  A session that starts without H.264 turns it on when the answer comes.
- The connection form opens the session as soon as it is connected. It showed
  "Connected" for two seconds first.
- On Linux, a session no longer ends with a heartbeat timeout only because
  the server has nothing to send, such as FreeRDP's shadow server while its
  screen stands still. The client reconnected every 15 seconds. It now also
  checks whether the server's computer still acknowledges its data.
- Added the library methods `RestartGraphics`, for a new receiver of the
  picture in a running session, and `ReadFramebuffer`, which reads the
  screen between two updates.
- Without the graphics pipeline, the desktop viewer now copies only the area
  that a batch of updates changed to its window, not the whole frame. At
  1280×1024, a typed character reached the viewer's picture in under
  0.05 ms where it took 0.7 to 0.9 ms. Updates that change most of the
  screen take as long as before, and so does the time until the window
  shows a frame.
- Added the library method `FramebufferWriteRectTopDown`, which copies one
  rectangle of the framebuffer.
- Ctrl+C in the terminal and SIGTERM now end the desktop viewer and the web
  viewer as closing them does: the session is closed, its end is printed
  and, with `-stats`, its total. Until now only a session without a viewer
  did that, and a viewer's program just stopped. A second signal ends the
  program at once.
- Keys and the mouse no longer wait for a whole message of another channel,
  such as the megabyte of a file that the server reads from a redirected
  drive. Such a message now goes out in its 1600-byte chunks, and input
  and other channels go between them. On a 27 Mbit/s connection each input
  event had waited about a third of a second during such a copy, and the
  desktop viewer's window stalled with it.
- `-stats` also prints how long input events took to be written to the
  connection, and the library's `Stats` has them as `Input`. A key or a
  mouse move waits while another message is written, such as a file's data
  from a redirected drive.
- With `-log RDPDR`, the client logs for each redirected drive at the end
  of a session how many requests it got, how many waited at most behind a
  running one, and the largest request and reply.
- A redirected drive no longer stops the session while it reads, writes or
  lists a directory. Each drive now answers its requests in order on a
  goroutine of its own. Until now they ran where the client reads the
  connection, so a slow disk or a network mount froze the picture and the
  sound.
- A device that answers after a reconnect, such as a serial port whose read
  returned late, no longer sends that answer to the new connection, whose
  server could take it for the answer to another request.
- Added the switches `-require-nla` and `-require-tls`, also for profiles.
  With the first, the client refuses a server that does not select NLA, so
  the password is sent only through CredSSP. With the second it refuses
  Standard RDP Security. Until now only a program using the library could
  ask for either, and the CLI always accepted a weaker mode.
- The single-window desktop viewer now sends keyboard, mouse and resize
  input through a bounded background queue instead of writing directly on
  Ebitengine's UI loop. Adjacent pointer moves and resizes coalesce while
  writes back up, stale queued input is dropped on disconnect or
  reconnect, and a stalled network write no longer freezes the window,
  Right Ctrl+F4 or closing it.
- Connection finalization and reactivation no longer count virtual channel
  packets against the 10-PDU share limit while waiting for Synchronize,
  Control or Font Map, using a separate 1,024-PDU virtual channel ceiling
  instead so servers that open several channels before Font Map do not
  fail setup.
- Set Surface Bits and Stream Surface Bits now skip the optional 24-byte
  extended bitmap header when `EX_COMPRESSED_BITMAP_HEADER_PRESENT` is
  set, convert uncompressed pixels according to their declared color depth
  (converting 32-bit wire BGRX to opaque RGBA instead of leaving red/blue
  swapped and raw alpha unchanged), and reject truncated or oversized
  payloads.
- Added the `-single-auth-attempt` switch (and `single-auth-attempt`
  profile option) to wire `Options.SingleAuthAttempt` in the CLI, stopping
  TLS/CredSSP version probes, TLS fallback and automatic reconnects once
  NLA has sent credentials so a server that drops the socket cannot
  trigger repeated failed logons and lock out an account.
- Client input events (keyboard scancodes, Unicode characters, lock
  keys, mouse moves and buttons, extended mouse buttons and wheel clicks)
  now advertise `INPUT_FLAG_FASTPATH_INPUT`, `INPUT_FLAG_FASTPATH_INPUT2`
  and `INPUT_FLAG_UNICODE` and travel as compact Fast-Path Input Event PDUs
  (MS-RDPBCGR 2.2.8.1.2, including Standard RDP Security RC4 encryption
  when active) whenever the server advertises fast-path input support,
  falling back to slow-path Share Data Input PDUs otherwise. `SendPause`
  always sends a slow-path PDU, because xrdp 0.10.1 and 0.10.4 read
  Pause as Ctrl+Break on the fast path.
- Directory searches on each redirected drive now share an 8 MiB limit
  for saved names and release them with the last result. A search that
  exceeds the limit fails before returning any names. An initial search
  with no matches now reports `STATUS_NO_SUCH_FILE`, while a request
  past the last match reports `STATUS_NO_MORE_FILES`.
- If the initial lock-key synchronization fails, connection setup now
  stops before sending Font List. The error preserves both
  `ErrFinalizationFailed` and the underlying write failure.
- Profile switches such as `no-dpr` and `interpolate` now preserve
  later host and port overrides. A later `false` disables a switch.
  The CLI preserves flag-like values, respects `--` and rejects
  positional arguments and empty `-config` paths.
- The CLI and profiles now require decimal ports from 1 to 65535.
  The connection form keeps a port supplied without a host. Go callers
  can still use zero for 3389. Other out-of-range ports return an error.
- Numeric USB selectors with both components zero now fail at startup.
  Use `auto` or `*` for automatic selection.
- Closing a redirected serial or parallel port cancels pending reads
  before acknowledging the close. Session shutdown drops their replies.
  Each port accepts up to 64 outstanding reads requesting at most
  16 MiB in total. Only the active read allocates a data buffer.
  On Unix, parallel devices outside Go's poller now use interruptible
  retries when a transfer would block.
- Each redirected serial or parallel port now allows one open at a time.
  Requests from an earlier open can no longer read, write, change settings
  or close a reopened port.
- On Linux, resetting or reopening a serial port now restores one stop
  bit even if the previous configuration used two.
- On Linux, serial XOFF and XON requests now pause and resume output
  without inserting control bytes into device commands. Closing a
  paused port releases the pause for the next open.
- Redirected serial ports now report new input to applications waiting
  for `RXCHAR`. An idle wait stays pending until input arrives, the
  mask changes or the port resets or closes. Unsupported event masks
  return `STATUS_INVALID_PARAMETER`.
- Serial flow control now distinguishes disabled, enabled and automatic
  DTR and RTS modes. Windows also supports RTS toggle. On Linux, request
  RTS and CTS handshaking together. Unsupported combinations fail
  instead of silently selecting a different mode.
- A disconnected serial port now returns errors for unavailable
  character settings, flow control, queue status and reset. Rejected
  settings no longer replace the last accepted values.
- Waiting for a smart card transaction no longer stalls the session.
  Cancel and EndTransaction can get through while the card is busy.
  Other commands on the same handle keep their order. A successful
  Cancel also completes reader waits that missed the native wakeup.
  Session shutdown discards unsent smart card replies and waits for
  sends already in progress.
- Added file drops to the single-window desktop viewer. Review the
  computer and file names, choose Share, then paste in the remote
  folder. The server must support clipboard file streaming. Library
  users can opt in with `ClipboardFiles` and `PrepareClipboardFiles`.
- A restart of the remote clipboard process now clears outstanding
  format list acknowledgements so a new copy can proceed.
- On Linux, copy files in a file manager and press Ctrl+V in a remote
  folder in the single-window viewer. **Share and paste** sends the
  shortcut once the server accepts the files. Switching windows alone
  keeps file selections local. With `-no-clipboard`, the single-window
  viewer skips clipboard reads during a session.
- The single-window viewer now keeps room for key and mouse button
  releases during network stalls. A full input queue could previously
  leave a modifier held or a drag active in the remote session.
- The graphics pipeline now acknowledges frames in order after copying
  their updates. If an acknowledgement write fails, the client reports
  the error and follows the session's reconnect policy.
- Screen refreshes and diagnostic snapshots now copy pixels safely while
  the desktop is drawing or resizing. A refresh also picks up the new
  framebuffer size when the window is still showing the old one.
- A rejected graphics channel or a failed response to its creation now
  leaves the existing display running.
- Offscreen graphics stay hidden until copied or mapped to the desktop.
  Queued bitmap and video updates follow the current mapping and are
  discarded when the server deletes their surface.
- The client now acknowledges legacy surface frames only when negotiated
  for the active desktop. A failed reply reports the original write error
  during setup and during an active session.
- A browser tab or desktop monitor that falls behind now gets a fresh
  picture after its queue overflows. Browser video asks for a new key
  frame. Desktop windows retain the latest resize and keyboard lock
  request while catching up.
- The desktop viewer uploads packed opaque EGFX rectangles directly and
  reuses its framebuffer scratch space for padded rows. This saves one
  full-screen RGBA buffer and reduces the work per frame.
- `just test-windows` tests the client and both viewers against
  Windows 11 in a virtual machine, which `scripts/windows-vm.sh` installs
  in Docker from Microsoft's Windows 11 Enterprise evaluation, checking
  what a window in the Windows session received. The compatibility guide
  records what works and that a connection with nothing copied locally
  empties the session's clipboard, as Windows has it for FreeRDP's
  client too. It also records that Windows can paste an older copy when
  a new one follows a paste at once.
- With `-keyboard unicode`, characters typed with AltGr, such as `@` on
  the Slovenian layout, reach Windows from both viewers. They were lost,
  because the viewers also held Alt down in the session. Right Alt now
  goes there only with a key that types no character, with a mouse
  button, or when tapped alone.
- A turn of the wheel by several clicks reaches a Windows session whole.
  `SendMouseWheel` sends it as events of two clicks, with one of a
  single click for an odd turn, each in its own Input PDU and 10 ms
  after the one before, and returns when the last is sent: 20 ms later
  for six clicks, and up to 310 ms for the 64 clicks it sends at most.
  Before, every click went as an event of its own, all at once in one
  PDU, and Windows 11 gave a window less than the whole turn in 16 of
  20 turns of six clicks. The compatibility guide records what was
  measured, and that a link that holds packets back for longer than
  10 ms can still shorten a long turn.
- A full redirected drive queue no longer holds up shutdown or
  reconnection. Waiting requests are discarded when the connection
  ends. The operation already running can finish and release its files.
- After connection setup each outgoing packet has 30 seconds to
  finish writing. A stalled or partial write ends the connection and
  allows automatic reconnect even if the server keeps sending frames.
- Input and redraw requests waiting to be written now return
  `ErrNotConnected` when their connection ends. A wheel turn stops
  there too, so remaining clicks cannot reach a new desktop.
- The web and desktop viewers now read both desktop dimensions
  together during startup. Tabs keep their last size during a loss
  and receive changes that arrive while they attach. The CLI, form
  and Retry keep their settings separate from the live session.
  Library callers can use `Options.Clone` to do the same.
- During server reactivation the client now discards any packet
  that finishes reading after the connection ends. A late bitmap,
  channel message or resize can no longer reach the viewer this way.
- Ctrl+C and SIGTERM now interrupt the first direct GUI or headless
  connection, including a stalled dial or handshake. The CLI reports
  the stop once and exits with status 0.
- A slow browser tab or desktop monitor window now has a fixed limit
  on queued picture data. When it falls behind, the viewer sends a
  fresh picture in bounded pieces while other displays keep drawing.
- The browser releases its camera on connection loss, tab disconnection
  and capture errors. A late permission grant or frame from an earlier
  request can no longer start or feed a replacement capture.
- Microphone recording now stops when the channel or session closes
  and before a reconnect attempt. Late browser permission grants,
  audio callbacks and queued recording blocks no longer carry over
  to a replacement microphone or another channel using the same ID.
- The client starts microphone capture only after both opening replies
  succeed. A format change now waits for the current packet to finish
  and confirms the new format before sending samples in it.
- The client refuses a second dynamic channel with an ID still in use.
  The original channel keeps its pending messages and close callback.
  The server can reuse the ID once the channel closes.
- Audio playback can reopen after a channel closes, a request is
  refused or the Create Response fails. A second simultaneous playback
  request now receives a refusal and the first channel keeps working.
- Playback and microphone capture now wait for a complete format list
  and successful replies. They skip PCM layouts with inconsistent
  frame sizes or byte rates. A fresh offer can restart negotiation.
- Added `just test-krdp-buttons` on Linux to check Back and Forward
  through the library and both viewers against a local KDE Docker image.
- Microphone PCM packets now contain the number of frames requested
  by the server, even when a sample spans two calls. The client rejects
  requests for zero frames or more than 1 MiB of PCM per packet.
- Empty microphone input keeps the silence timer running. While waiting
  for capture, 8-bit microphones now send the unsigned midpoint, 128.
- The browser viewer now sends each press and release when mouse buttons
  overlap, including Back and Forward. Cancelling a drag or losing
  pointer capture releases the remaining buttons in the session.
- The Windows and KDE test suites now check Back and Forward in File
  Explorer and Dolphin through both viewers. They also check that the
  library reaches the same desktop after an automatic reconnect with
  NLA required. The local image for `just test-krdp-buttons` now needs
  Dolphin and `qdbus6`.
- In the browser viewer's Unicode mode, releasing Ctrl or Alt before a
  shortcut's letter now releases the letter too. The viewer also avoids
  extra releases for typed text and keys it released on focus loss.
- The browser viewer discards input during a reconnect, even before
  the dialog appears. It no longer replays new keys or clicks after
  recovery. Back and Forward on the dialog leave the tab in place.
- A new browser tab waits for the RDP connection before forwarding
  input. Keystrokes during multi-display sign-in no longer land on
  the desktop when sign-in finishes.
- The KDE test suite now also checks Back and Forward in Firefox through
  both viewers, and `scripts/krdp-buttons-manual.sh` opens the desktop
  viewer on the same guest to try a real mouse. The local image for
  `just test-krdp-buttons` now also needs Firefox and Python 3. The
  compatibility guide notes that KRDP before 6.8.0 drops both buttons.
  `scripts/webkit-buttons-probe.sh` shows what WebKitGTK tells a page
  about them: both arrive as a left button with nothing held, so the
  browser viewer's page cannot send them from a WebKitGTK view.
- On Linux both viewers now show when the remote computer stops
  answering, before the heartbeat gives the connection up. The picture
  turns grey under a notice two seconds after something the client sent
  went unacknowledged, and the colours return with the answer. Input
  goes on meanwhile. The library reports it through the new `OnStall`
  callback and `Stalled`. Neither appears on other systems or with the
  heartbeat off.
- The KDE test suite now reconnects both viewers through a relay that it
  cuts, and clicks as their reconnect dialog closes. KRDP 6.8.4 loses
  only input sent in the instant the client reports the new connection,
  so the first click after the dialog arrives; the library and
  compatibility guides give the measured times. A new library test logs
  that gap against the first new frame. The compatibility guide also
  notes that KRDP ignores the lock keys' states a client sends.

## Inherited upstream history

These entries describe the upstream project before the fork.

### v1.0.3

- **Device redirection fixed on Windows 10 / Server 2016–2022.** The `rdpsnd`
  static channel is now advertised in the GCC Client Network Data whenever any
  device redirection (drive, printer, serial, parallel, or smartcard) is
  configured. Windows 10 and Server 2016–2022 only initialize the `rdpdr` device
  redirector when `rdpsnd` is also present — without it the server joins the
  `rdpdr` channel but never sends the RDPDR Server Announce, so redirection
  silently failed. (Windows 11 dropped this coupling, which is why it worked
  there.) The channel is advertised solely to satisfy this gate; audio still
  flows over the `AUDIO_PLAYBACK_DVC` dynamic channel.
- **Drive redirection:** device announce `DeviceData` is now encoded as ASCII
  rather than UTF-16, matching the MS reference client.

### v1.0.2

- GUI viewer: mouse cursor is now rendered visibly (white background) in editor
  contexts.

### v1.0.1

- GUI viewer DPI behavior aligned with the web client: `-gui WxH` now specifies
  the *logical* window size, with the RDP session rendered at `W*DPR x H*DPR`.
  Both viewers default to nearest-neighbor filtering; `-interpolate` switches to
  bilinear, and `-no-dpr` forces `DPR=1.0`.
