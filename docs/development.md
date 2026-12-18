# Build and test

Start in the repository root with the [required toolchain](../REQUIREMENTS.md).
The web viewer embeds [index.html](../display/web/index.html) in the binary.
Rebuild the client after editing that file. No JavaScript package manager
is needed.

## Choose a build

The [requirements guide](../REQUIREMENTS.md) builds a single native or
web client under `bin/<os>-<arch>/`. The existing [Bash helper](../build.sh)
uses its own output names. With no arguments it selects `prod`. Building
does not run vet or tests.

| Helper mode | Behavior |
| --- | --- |
| `prod` | GUI and web, trimmed paths, stripped debug information |
| `debug` | GUI and web, optimizations and inlining disabled |
| `web` | Web and headless only, cgo disabled |
| `race` or `race-gui` | Race-instrumented web or GUI build |
| `test` or `test-race` | Vet followed by uncached default or race tests |
| `all` | Web builds for Linux, Windows and macOS, each on amd64 and arm64, under `dist/` |

The helper writes a single native build at the repository root. It accepts
a second argument such as `windows/amd64` for the `web`, `debug` and `prod`
targets. For isolated artifacts, the following direct commands use explicit
paths and keep different targets separate.

Cross-compile a Windows amd64 web client from a POSIX shell.

```bash
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath \
  -o bin/windows-amd64/gopher-rdp-web.exe ./client && \
echo OK;
```

Cross-compile a macOS arm64 web client.

```bash
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath \
  -o bin/darwin-arm64/gopher-rdp-web ./client && \
echo OK;
```

The same pattern covers Windows arm64, macOS amd64 and Linux arm64.
Match the output directory to the target and use `.exe` only for Windows.
Run the resulting application on the intended system before making a
runtime compatibility claim.

## Test a change

Start with the affected packages. For example, check the CLI configuration
parser and browser viewer without a remote desktop.

```bash
go test -count=1 ./client ./display/web && \
echo OK;
```

Vet and test all packages in the default build, including the
[executable documentation](../example_test.go).

```bash
go vet ./... && \
go test -count=1 ./... && \
echo OK;
```

Run all packages as a 32-bit build. It catches constants and values
that overflow a 32-bit `int`, such as an NTSTATUS above 0x7FFFFFFF,
which a 64-bit build hides.

```bash
GOARCH=386 CGO_ENABLED=0 go test -count=1 ./... && \
echo OK;
```

Check concurrent behavior on a platform with Go race detector support.

```bash
go test -race -count=1 ./... && \
echo OK;
```

Run the tagged client and viewer tests. They need no display; the window
tests below open windows and start their own Xvfb.

```bash
go test -count=1 -tags gui ./client ./display/gui && \
echo OK;
```

The window tests open a child viewer window, a session viewer and the
connection form on a private Xvfb display, draw into them and send key,
mouse and resize events with xdotool. A plain `go test` skips them. Run
them with the [window test script](../scripts/gui-window-test.sh), which
needs Xvfb, xdotool and ImageMagick. Extra arguments such as `-v` go to
`go test`.

```bash
scripts/gui-window-test.sh && \
echo OK;
```

Check the child viewer window and the connection form for data races.

```bash
scripts/gui-window-test.sh -race && \
echo OK;
```

The [form smoke test](../scripts/gui-form-smoke.py) runs a GUI build
against FreeRDP's shadow server on 127.0.0.1. It checks that the form
reports a refused connection and then turns into the session. It needs
Xvfb, xdotool, ImageMagick and `freerdp-shadow-cli3`, and prints
where it saved its screenshots. The shadow server sends gopher-rdp
no frames, so this checks the handover, not the remote picture.

```bash
out="$(mktemp -d)" && \
client="bin/$(go env GOOS)-$(go env GOARCH)/gopher-rdp" && \
go build -tags gui -o "$client" ./client && \
python3 -B scripts/gui-form-smoke.py --out "$out" --client "$client" && \
echo OK;
```

The [NLA check](../scripts/nla-shadow-check.sh) signs a client build in
to FreeRDP's shadow server with NLA, on a private Xvfb display, and
checks that a wrong password is refused. When `xfreerdp3` is installed,
it signs in first to show that the server works. The check needs
`xvfb-run`, `freerdp-shadow-cli3` and `winpr-hash3`, and prints where it
saved its logs.

```bash
client="bin/$(go env GOOS)-$(go env GOARCH)/gopher-rdp-web" && \
CGO_ENABLED=0 go build -o "$client" ./client && \
scripts/nla-shadow-check.sh "$client" && \
echo OK;
```

The [CLI comparison](../scripts/cli-compare.py) runs two client builds
through the same command lines and reports each case whose exit status,
output or created files differ. Use it after changing the CLI. Each run
gets a fresh directory and home; connecting cases use the closed port
127.0.0.1:1. This builds the committed client as the reference.

```bash
src="$(mktemp -d)" && \
out="$PWD/bin/$(go env GOOS)-$(go env GOARCH)/cli-compare" && \
mkdir -p "$out" && \
git archive HEAD | tar -x -C "$src" && \
(cd "$src" && CGO_ENABLED=0 go build -o "$out/gopher-rdp-ref" ./client) && \
rm -rf "${src:?}" && \
echo OK;
```

This compares the working tree's client with that reference. It exits
with status 1 and shows the differences when any case differs.

```bash
out="bin/$(go env GOOS)-$(go env GOARCH)/cli-compare" && \
CGO_ENABLED=0 go build -o "$out/gopher-rdp" ./client && \
python3 -B scripts/cli-compare.py "$out/gopher-rdp-ref" "$out/gopher-rdp" && \
echo OK;
```

Inspect coverage without creating a report file.

```bash
go test -cover ./... && \
echo OK;
```

## Check documentation

When a flag changes, compare the [CLI reference](cli.md) and
[commented profile](../gopher-rdp.conf) with the parser and the help
printed by the [web build](../REQUIREMENTS.md). Run each changed command
in a fresh shell. Check relative links and heading anchors in the rendered
Markdown. Keep any credentials or viewer URLs out of logs and captures.

For an API change, inspect the generated documentation and run the
[Go examples](library.md#start-offline). Keep examples that need a live
server free of output assertions so the test runner only compiles them.

## Check a regression test

The repository includes targeted mutation cases.

- [Activation cases](../scripts/mutants/activation-tests.json) check the
  negotiated capabilities, packet lengths and redirection fields. An
  in-memory connection captures the client's Confirm Active response.
- [Audio cases](../scripts/mutants/audio-tests.json) check ADPCM block sizes,
  split microphone samples, format changes during sends and stereo playback.
- [Bitmap cases](../scripts/mutants/bitmap-tests.json) check surface limits,
  NSCodec row padding and ClearCodec layers, glyphs and column caches.
- [Bulk compression cases](../scripts/mutants/bulk-tests.json) check MPPC
  dictionary limits, ZGFX segment sizes, bit counts and overlapping matches.
- [Client and protocol cases](../scripts/mutants/client-protocol-tests.json)
  cover profile flags, frame acknowledgements, camera samples and Unix baud rates.
- [Clipboard cases](../scripts/mutants/cliprdr-tests.json) check request
  ordering, failed transfers, the sharing toggle and bitmap conversion
  with an in-memory channel.
- [Display cases](../scripts/mutants/display-tests.json) cover pixel conversion,
  monitor clipping and WebSocket frames. Clipboard tests on Linux and macOS
  use temporary helper programs and leave the system clipboard untouched.
- [EGFX cases](../scripts/mutants/egfx-tests.json) check surface and cache
  copies, bitmap row strides, progressive tile reuse and H.264 frame delivery.
- [GUI form cases](../scripts/mutants/gui-form-tests.json) check the
  connection form's editing and selection, click positions, focus order,
  address parsing, size limits, password masking, layout and messages.
  Add `-tags gui` to `go test`.
- [GUI window cases](../scripts/mutants/gui-window-tests.json) check bitmap
  placement and clipping, key and mouse flags, resize requests and
  disconnects in a child viewer window, and typing over selections,
  clicks and double clicks, Ctrl+A, Shift+Tab, retries, the success
  notice and Escape in the connection form, and the extended-key flag
  both desktop viewers send. Run the window test script with `-race` in
  place of `go test` for these.
- [GUI keyboard grab cases](../scripts/mutants/gui-keyboard-grab-tests.json)
  check how the desktop viewers find their window, grab and release the
  keyboard as focus, the session and `-grab-keyboard` require, and hand
  grabbed keys back, plus the child windows' init message. Run them like
  the window cases.
- [MCS cases](../scripts/mutants/mcs-tests.json) check BER and GCC lengths,
  UTF-16 fields, monitor coordinates, channel IDs and packet framing.
  An in-memory connection captures plain and encrypted writes.
- [NLA cases](../scripts/mutants/nla-tests.json) check CredSSP version
  negotiation, pubKeyAuth in both directions and when the client sends
  it again, the mechListMIC, server errors, the sealed credentials, the
  NTLM Authenticate layout and its length limits, the client's AV_PAIRs
  and MD4. [A fake server](../protocol/nla/credssp_server_test.go)
  checks each client message, answering like Windows or like FreeRDP's
  server library.
- [Drawing order cache cases](../scripts/mutants/order-cache-tests.json)
  check bitmap lengths, row order, palette selection and glyph updates.
- [Drawing order decoder cases](../scripts/mutants/order-decode-tests.json)
  check session resets, field masks, clipping and text coordinates.
  [Decoder tests](../protocol/orders/decode_test.go) truncate each of
  the 16 primary order types at every byte boundary.
- [Drawing order rendering cases](../scripts/mutants/order-render-tests.json)
  cover point lists, brush origins, desktop saves and glyph placement.
  [FuzzRenderOrders](../protocol/orders/render_fuzz_test.go) compares
  rendered text tiles with direct framebuffer writes on a blank screen.
- [Client drawing cases](../scripts/mutants/client-draw-tests.json) check
  how the client clips raster orders and text to their source, the screen
  and the order's bounds, and the brush rows, colors and origins it uses.
  [FuzzBlit](../client_draw_fuzz_test.go) compares six orders with a
  per-pixel model of the framebuffer.
- [Bitmap update cases](../scripts/mutants/client-bitmap-tests.json) check
  uncompressed row order and padding, cropping, color depth conversion,
  and framebuffer reads and writes across every edge of the screen.
  [FuzzBitmapRects](../client_bitmap_fuzz_test.go) checks that a bitmap
  changes nothing outside its destination.
- [Input and resize cases](../scripts/mutants/client-input-tests.json)
  check how mouse, wheel and refresh positions are clamped, the desktop
  size a resize stores and the box a multi-monitor layout spans.
- [Connection cases](../scripts/mutants/client-connect-tests.json) check
  the order of TLS and CredSSP retries, the TLS-only and legacy fallbacks,
  refused credentials, certificate checks, the TLS time limit and that
  every failed attempt closes its connection. The
  [fake server](../client_connect_test.go) runs on a loopback port.
- [Receive path cases](../scripts/mutants/client-receive-tests.json)
  check static virtual channel reassembly and its limits, bulk
  compression, fast-path fragments and the receive loop's dispatch.
- [Channel setup cases](../scripts/mutants/client-channels-tests.json)
  check the static channels the client requests and which handler takes
  each dynamic channel. [The tests](../client_channels_test.go) run
  `mcsConnect` against a scripted Connect Response and open channels
  with real Create Requests.
- [Finalization cases](../scripts/mutants/client-finalization-tests.json)
  check the order in which [the client](../client_finalization_test.go)
  sends its finalization PDUs and reads the server's, the limit on PDUs
  read per step, channel data and Set Error Info during finalization.
- [CLI cases](../scripts/mutants/client-cli-tests.json) check how the
  [command line](../client/main_test.go) becomes arguments and options,
  the profiles, the log file, the profiling server's Host check and the
  exit status of runs that stop before a session.
- [Option cases](../scripts/mutants/options-tests.json) check the
  defaults `Options.Validate` fills in and what [it refuses](../options_test.go):
  a missing host, unsupported scales, monitor layouts and redirected
  devices without a name or a usable path.
- [Reset cases](../scripts/mutants/client-reset-tests.json) check that a
  reconnect [clears every session value](../client_reset_test.go), keeps
  the auto-reconnect cookie, and closes the handlers that hold devices,
  files or goroutines, as `Close` does.
- [Licensing cases](../scripts/mutants/client-licensing-tests.json) check
  the MS-RDPELE handshake against [a license server](../client_licensing_test.go)
  with an RSA key: the encrypted pre-master secret, the challenge
  response, and how each stage ends on an alert or an unexpected message.
- [Packet framing cases](../scripts/mutants/framing-tests.json) check dynamic
  channel fragments, monitor layouts, fast-path updates, TPKT writes and
  X.224 negotiation with in-memory transports.
- [PPM cases](../scripts/mutants/ppm-tests.json) cover pixel output and write
  and close failures.
- [RemoteFX cases](../scripts/mutants/rfx-tests.json) check tile ordering,
  cache updates, stream lengths, coefficient decoding and pixel colors.
- [RLE cases](../scripts/mutants/rle-tests.json) check interleaved run
  lengths, foreground masks, planar scanlines, chroma and buffer reuse.
- [Linux USB cases](../scripts/mutants/usb-tests.json) check the ioctl
  arguments, interface selection and claim fallback with simulated devices.
- [Web cases](../scripts/mutants/web-tests.json) cover control messages and
  reporting of failed page writes.
- [Viewer cases](../scripts/mutants/web-viewer-tests.json) check microphone
  conversion, clipboard image ownership, keyboard and wheel events,
  display sizes and frame encoding.

In a disposable copy, run the named package with the case's `run` filter.
Confirm the test passes first. Replace `old` with `new` once in `file`,
then repeat the test. Confirm it fails on the intended assertion. A build
error leaves the case unverified. Start each case from an unchanged copy.

## Resources

- [Contribution guide](../CONTRIBUTING.md)
- [Go command reference](https://pkg.go.dev/cmd/go)
- [Go race detector](https://go.dev/doc/articles/race_detector)
