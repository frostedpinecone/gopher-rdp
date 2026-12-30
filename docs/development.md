# Build and test

Start in the repository root with the [required toolchain](../REQUIREMENTS.md).
The web viewer embeds [index.html](../display/web/index.html) in the binary.
Rebuild the client after editing that file. No JavaScript package manager
is needed.

## Choose a build

Run `just` to list every command; the [justfile](../justfile) holds
them. Builds go to `bin/<os>-<arch>/` and keep their debug information.

| Command | Builds |
| --- | --- |
| `just build` | The desktop client, which also runs the web and headless modes: `gopher-rdp` |
| `just build-web` | The web and headless client without the desktop viewer or cgo: `gopher-rdp-web` |
| `just build-all` | Both clients |
| `just build-debug` | The desktop client without optimizations or inlining, under `debug/`, for a debugger |
| `just build-race` | Both clients with the race detector, under `race/` |
| `just package` | Stripped web clients for Linux, Windows and macOS on amd64 and arm64, in `dist/` |

`build`, `build-web` and `build-all` take an OS and an architecture.
Cross-compile a Windows amd64 web client.

```bash
just build-web windows amd64
```

Cross-compile a macOS arm64 desktop client. Ebitengine builds without cgo
for every target, so no C cross-compiler is needed.

```bash
just build darwin arm64
```

Run the resulting application on the intended system before making a
runtime compatibility claim.

## Test a change

Run the ordinary checks with the live test settings unset. In
particular, `GOPHER_RDP_WINDOWS` selects a Windows test profile and
`GOPHER_RDP_XRDP=1` enables container tests. Setting just
`GOPHER_RDP_BROWSER` can launch Chromium in both sets of page tests
before they check for a server. Scope those settings to the intended
test command.

Start with the affected packages. For example, check the CLI configuration
parser and browser viewer without a remote desktop.

```bash
go test -count=1 ./client ./display/web
```

Run the default gate on Linux. It vets for Linux, Windows and macOS,
tests the default build including the [executable documentation](../example_test.go),
then repeats the tests as a 32-bit build. When those pass, it runs
the linter and the format check and reports both. Lint includes the
`gui` tag. Run `just test-gui` separately for the tagged tests.

```bash
just check
```

On a host that can run Go's `386` binaries, run the default tests with
`GOARCH=386` and cgo disabled. This catches constants and values that
overflow a 32-bit `int`, such as an NTSTATUS above 0x7FFFFFFF.

```bash
just test-386
```

Lint with the [project configuration](../.golangci.yml) for this host,
Windows, macOS and the `gui` build tag. It needs
[golangci-lint](https://golangci-lint.run/) 2.15 or newer.

```bash
just lint
```

List the Go files that gofmt would change. `just fmt` formats them.

```bash
just fmt-check
```

Check concurrent behavior on a platform with Go race detector support.

```bash
just race
```

Run the tagged client and viewer tests. They skip the interactive
window tests unless you enable them explicitly.

```bash
just test-gui
```

The window tests open a child viewer window, a session viewer and the
connection form on a private Xvfb display, draw into them and send key,
mouse and resize events with xdotool. Those of the [client](../client/interrupt_window_test.go)
run the program itself with `-gui` and stop it with a signal. A plain
`go test` skips them. They
need `xvfb-run` with `--auto-display`, Xvfb, xauth, timeout, setxkbmap,
xdotool, ImageMagick and libXfixes, which the pointer tests load to read
the pointer X shows. The [launcher](../scripts/gui-window-test.sh)
uses `--wait=0` when available. It gives setxkbmap up to three seconds
to configure the private display so the viewer receives Ctrl+Alt+F4.
If setup fails, the tests never start. Extra arguments such as `-v`
go to `go test`.

```bash
just test-window
```

Check the child viewer window and the connection form for data races.

```bash
just test-window -race
```

Xvfb has no window manager. This check drags a viewer window's edge in
KDE's KWin, started inside a private headless Sway, and requires the
window to keep its new size, also after F11 twice. It needs sway, grim,
kwin_wayland, Xwayland, xdotool, Python 3 and a GPU. The script's header
says how it works.

```bash
scripts/kwin-resize-test.sh
```

The pcscd tests run the smart card backend against the installed pcscd.
The [launcher](../scripts/pcscd-test.sh) starts a private pcscd as the
current user under bubblewrap, with its socket in a temporary directory,
so no system pcscd or polkit takes part; the private daemon sees no
readers. A plain `go test` skips these tests and checks the same backend
against a stand-in for pcscd. They need bwrap and pcscd. Extra arguments
such as `-v` go to `go test`.

```bash
just test-pcscd
```

The page tests load the web viewer's page in headless Chromium, driven
over its DevTools protocol by [browser_test.go](../display/web/browser_test.go),
with a test server that records what the page sends over its WebSocket.
They check the keys and mouse buttons the page releases, the pointer
messages of a drag, and that the back and forward buttons reach the
session without taking the browser back, and what the page draws from
H.264 pictures. The [capture tests](../display/web/browser_capture_test.go)
use synthetic tracks to check late permission grants, worklet loads,
queued microphone samples, encoder failures, disconnects and both
video element fallbacks.

The recipe takes Chromium from `GOPHER_RDP_BROWSER` or `PATH`, and
each run gets a private profile and home. A plain `go test` skips
these tests. Extra arguments such as `-v` go to `go test`.

```bash
just test-browser
```

The shadow test plays a moving pattern on a private Xvfb screen that
FreeRDP's shadow server shares on 127.0.0.1, and opens the web viewer's page
on it in headless Chromium: with AVC444 on WebGL in software, on WebGL on the
graphics card and on Canvas 2D, and with AVC420. It then stops the pattern and compares the page with the screen
([shadow_browser_test.go](../display/web/shadow_browser_test.go)). A second
test opens pages late, on a still screen: two that decode H.264 and two that
cannot. A [third one](../display/web/webkit_browser_test.go) plays the pattern
in WebKitGTK's MiniBrowser, which `GOPHER_RDP_WEBKIT` can name, through
WebKitWebDriver; it is skipped without them. The recipe needs
Chromium, Xvfb, `ffplay`, ImageMagick and `freerdp-shadow-cli3`, which
`GOPHER_RDP_SHADOW` can name. A plain `go test` skips it. With `-v` it also
logs the processor time that Chromium used. Set `GOPHER_RDP_SHADOW_OUT` to a
folder to keep both pictures.

```bash
just test-shadow
```

The KRDP tests open the same late pages and WebKitGTK against KRDP, which
ignores requests to redraw. The [script](../scripts/krdp-test.sh) starts krdpserver on
127.0.0.1 in a KWin session of its own, without a screen, devices or the
desktop's session bus, so a KRDP server that shares your desktop is left
alone. It needs krdpserver, KWin, PipeWire, WirePlumber, Spectacle,
`ffplay`, openssl, Chromium and a GPU. Extra arguments such as `-test.v` go
to the test binary.

```bash
just test-krdp
```

To check the mouse's Back and Forward buttons on Linux, supply the
exact tag of a **trusted local KDE image** in place of `kde-neon:local`.
Docker gives it access to the GPU render node `/dev/dri/renderD128`.
The [test setup](../internal/krdptest/session.sh) needs a non-root
image user, Bash, D-Bus, KWin, KRDP, PipeWire, WirePlumber, OpenSSL,
`ss`, Qt Quick with `/usr/lib/qt6/bin/qml`, Dolphin, `qdbus6`, Firefox
and Python 3. The host needs Chromium, the window tests' tools and a
working H.264 decoder for the desktop viewer.

```bash
just test-krdp-buttons kde-neon:local
```

The recipe runs the library, Chromium page and desktop window in
sequence. Each gets its own container, random password, loopback port
and virtual Wayland desktop. A Qt window checks that each button goes
down and up between left and right control clicks. Chromium also
presses Forward while holding Back and releases Back first. Both
viewers navigate between two temporary folders in Dolphin. Its
private D-Bus session reports which folder is open. Both also open a
second local page in Firefox with a left click, then go back and
forward between the two pages. Each page reports when Firefox has
painted it, and a dead proxy in the test profile keeps Firefox off the
network. Chromium also
checks that the local tab stays on the viewer. The desktop viewer also
connects to a container's own address and loses its network while the
pointer moves: the notice of a connection that
[does not answer](gui-viewer.md#lost-and-ended-connections) must show
within eight seconds. The [library test](../client_krdp_test.go)
breaks the TCP connection after Back, requires NLA on the automatic
reconnect and sends Forward after the first new frame. Both viewers
make the same reconnect through a
[relay](../internal/krdptest/relay.go) that the test cuts, and click
Forward as soon as the reconnect dialog closes: the desktop viewer's
test hears of the tick that closes it and the page's test polls every
20 ms. A second library test clicks every five milliseconds from the
reconnect and logs how many clicks KRDP missed and when its first new
frame came. It fails if a click sent after that frame is lost. The tests use
simulated input and remove the containers afterwards. They never pull an image
or mount host files.

To try a real mouse, run the next script with the same image after
`just build`. It opens the desktop viewer on the guest's event window in
your own desktop session. Click once in the viewer, press the mouse's
Back and Forward buttons and close the window. The script then prints
each press and release that the guest's application received. It tells
a mouse or desktop that gives the viewer no side buttons apart from a
server that drops them.

```bash
scripts/krdp-buttons-manual.sh kde-neon:local
```

To see what a WebKitGTK build tells a page about those buttons, run the
next probe. It opens a blank page in WebKitGTK's `MiniBrowser` on a
private Xvfb display, presses X11 buttons 1, 8 and 9 and prints each
event's `button`, `buttons` and `which`. It needs the window tests'
tools, Python 3 and `MiniBrowser`. With webkit2gtk-4.1 2.54.6, and
with webkitgtk-6.0 2.54.6 named in `GOPHER_RDP_MINIBROWSER`, both
side buttons arrived as button 0 with no button held, which the viewer
page cannot send.

```bash
scripts/webkit-buttons-probe.sh
```

To compare speed and bandwidth before and after a change, the next recipe
runs `gopher-rdp -stats` with the web and the desktop viewer against the same
private KRDP server. It plays an idle screen, typing, a scrolling document
and a video, resizes the web viewer's window, and prints one line for each.
Run it alone, since other work on the computer changes the times. The desktop
viewer draws in software there, because Xvfb has no graphics card.

```bash
just stats-krdp
```

KRDP draws only through the graphics pipeline. For the desktop viewer's
other path, the next recipe runs it with `-no-gfx -stats` against FreeRDP's
shadow server through the same idle screen, typing, scrolling and video
([TestShadowStats](../display/web/stats_live_test.go)). Both draw in
software on Xvfb at 1280×1024, where the viewer keeps several processors
busy whatever it shows, so compare the times, not the load. The recipe
builds `gopher-rdp-stats` beside the other binaries, so a viewer that is
running is not replaced. To measure another build, name it in
`GOPHER_RDP_STATS_BINARY`.

```bash
just stats-shadow
```

The xrdp tests sign the library's client in to a real RDP server: xrdp
and xorgxrdp in a Docker image built from
[internal/xrdptest/docker](../internal/xrdptest/docker). Its test session
logs the key and button events X receives, and the tests read that log
and run `xclip`, `xset` and `xsetroot` in the session through
`docker exec`. They
check drawing, key symbols with the US and Slovenian layouts, Pause,
the lock keys, the clipboard's text both ways, an image copied in the
session, the wheel's directions, the back and forward buttons and the
transparency of a cursor with alpha, that `RequireTLS` accepts xrdp
with TLS and refuses it without, and that xrdp repeats the client's
security request.
The recipe then runs the web viewer's page in headless Chromium and the
desktop viewer on Xvfb against containers of their own, through the
page and window tests' launchers
([xrdp_browser_test.go](../display/web/xrdp_browser_test.go) and
[xrdp_window_test.go](../display/gui/xrdp_window_test.go)), so it also
needs Chromium, the window tests' tools and xclip, which the desktop
viewer uses for the clipboard. Through both viewers they check drags,
the ISO and AltGr keys, the numpad and lock keys, Unicode mode, the
wheel, the back and forward buttons, 20 pastes in a row, copies from
the session and that a new viewer leaves the session's copy alone. Each
test runs its own container on a random loopback port, with a random
password and caps of 1 GiB and two CPUs, and removes it afterwards. The
recipe builds the image first, which downloads Debian packages; set
`GOPHER_RDP_DOCKER_BUILD` to another build command. A plain `go test`
skips these tests. Extra arguments such as `-v` go to `go test`.

```bash
just test-xrdp
```

The recipe splits `GOPHER_RDP_DOCKER_BUILD` into words and runs them,
so set an environment variable in it with `env`. This one builds with
Docker's legacy builder, which takes memory and CPU caps that BuildKit
does not:

```bash
GOPHER_RDP_DOCKER_BUILD="env DOCKER_BUILDKIT=0 docker build --memory 2g --memory-swap 2g" just test-xrdp
```

The Windows tests sign the library's client in to Windows' own RDP
server with NLA: Windows 11 Enterprise in a QEMU/KVM virtual machine
that the third-party [dockurr/windows](https://github.com/dockur/windows)
image runs in a Docker container. [windows-vm.sh](../scripts/windows-vm.sh)
pins the image by digest and starts it. On its first start the image
downloads Microsoft's 90-day evaluation of Windows 11 Enterprise, about
8 GB, and installs it unattended with a local account, Remote Desktop
and [install.bat](../internal/wintest/oem/install.bat); together that
took 13 minutes where it was first run. Using the evaluation means
accepting Microsoft's evaluation terms. The script needs Docker that
the calling account can use, `/dev/kvm` and `/dev/net/tun`, and gives
the container both devices and `NET_ADMIN`.

Unlike the xrdp containers, the machine is kept: its folder,
`~/VMs/gopher-rdp-windows` unless `GOPHER_RDP_WINDOWS_DIR` names
another, holds the disk, a folder that Windows sees as drive `Z:`, and
`windows.conf`, a private gopher-rdp profile with the account's
generated password. RDP is published on `127.0.0.1:13389` and the
image's web console, which shows the machine's screen without RDP, on
`127.0.0.1:18006`. The machine gets 6 GiB of memory and 4 CPUs, and
the container a cap of 2 GiB more; `scripts/windows-vm.sh --help` lists
the variables that change the ports and sizes. The tests share the
machine's one desktop session and sign in one after the other.

The tests see what Windows made of the client's input through an
[agent](../internal/wintest/agent/agent.ps1) in the session, which
every sign-in starts from the shared folder. It runs PowerShell for
them, to read and set the session's clipboard and to open an
[event window](../internal/wintest/agent/events.ps1) that logs the
keys, characters, buttons and wheel turns it receives, so no check
goes through the connection it tests. The
[library's tests](../client_winvm_test.go) check the sign-in with
`RequireNLA`, drawing, keys with the US and Slovenian layouts, AltGr,
Pause and Ctrl+Break, the lock keys, the clipboard's text both ways,
a copy in the session for a client that has copied nothing, a bitmap
copied in the session as Windows' screenshots are, wheel turns of one
click and of several, and the back and forward buttons. The recipe then
runs the [web viewer's page](../display/web/winvm_browser_test.go) in
headless Chromium against the machine: the lock keys the page gives
with its first input, the ISO and AltGr keys, Ctrl+Pause, a drag, the
wheel, the back and forward buttons, Unicode mode with `@`, `é`, a
Japanese character, an emoji and Ctrl+C, 20 pastes in a row and a copy
from the session. Last come the desktop viewer's
[window tests](../display/gui/winvm_window_test.go) on Xvfb, which also
check Win+Pause, Caps Lock changed in another window, a paste from a
text box's menu, files pasted and dropped into a File Explorer folder,
a copy after locking the session and signing in again, and Windows'
Japanese input method. These tests need xclip.

Both viewers also navigate File Explorer back and forward between two
temporary folders with the mouse's side buttons. The Chromium test
checks that the local tab stays on the viewer with history entries
available in both directions. [TestWindowsReconnect](../client_winvm_test.go)
breaks the TCP connection between Back and Forward. It requires NLA
and checks that the same File Explorer window responds after recovery.

No test expects a copy made in the session to survive a new
connection, which empties the session's clipboard on Windows; the
[compatibility guide](compatibility.md#servers) describes why. A
plain `go test` skips these tests. Extra arguments such as `-v` go to
`go test`.

```bash
just test-windows
```

The machine keeps running afterwards. Stop it, which shuts Windows
down:

```bash
scripts/windows-vm.sh stop
```

Copy the stopped machine's disk, to return to this state later:

```bash
scripts/windows-vm.sh save
```

Replace the stopped machine's disk with that copy, which discards
everything Windows wrote since:

```bash
scripts/windows-vm.sh restore
```

Look at the running machine through the web viewer, with the profile
the script wrote:

```bash
gopher-rdp -config ~/VMs/gopher-rdp-windows/windows.conf -web
```

[TestWindowsWheelDelivery](../client_winvm_wheel_test.go) is a
measurement, not a check: it sends wheel turns of several clicks to the
running machine the way the client sends them, the way it sent them
before, the ways FreeRDP's clients do, and paced, over a link that
delivers the client's packets at once and over ones that deliver them
in clumps, and logs how often the whole turn reached a window. It takes about ten minutes and runs only when
asked:

```bash
GOPHER_RDP_WINDOWS_WHEEL=1 GOPHER_RDP_WINDOWS="$HOME/VMs/gopher-rdp-windows/windows.conf" go test -count=1 -timeout 30m -v -run '^TestWindowsWheelDelivery$' .
```

[TestWindowsPasteDelay](../client_winvm_paste_test.go) measures in about
three minutes how often Ctrl+V pastes an older copy when a new one
follows a paste at once:

```bash
GOPHER_RDP_WINDOWS_PASTE=1 GOPHER_RDP_WINDOWS="$HOME/VMs/gopher-rdp-windows/windows.conf" go test -count=1 -v -run '^TestWindowsPasteDelay$' .
```

To remove the machine, stop it, remove its container with
`docker rm gopher-rdp-windows` and delete its folder. When the
evaluation has run out, do that and let `just test-windows` install a
new one.

The form smoke test runs the desktop client against FreeRDP's shadow
server on 127.0.0.1. It checks that the form reports a refused connection,
then turns into the session and shows the server's screen, a plain colour.
It needs Xvfb, `xsetroot`, xdotool, ImageMagick and `freerdp-shadow-cli3`,
and prints where it saved its screenshots; name a folder to keep them there.

```bash
just smoke-form
```

The NLA check signs the web client in to FreeRDP's shadow server with
NLA, on a private Xvfb display, and checks that a wrong password is
refused. When `xfreerdp3` is installed, it signs in first to show that
the server works. It needs `xvfb-run`, `freerdp-shadow-cli3` and
`winpr-hash3`, and prints where it saved its logs. `just smoke` runs both
smoke tests.

```bash
just smoke-nla
```

Both smoke tests start the client in a private working directory and
pass an empty file with `-config`. This keeps settings in `gopher-rdp.conf`
beside the executable or in the caller's directory out of the test.

On Linux, run [the profile isolation check](../scripts/smoke-profiles.py)
after changing either launcher or the CLI's configuration lookup. It
needs the tools for both smoke tests and GNU `timeout`. It runs each
launcher with a disposable profile in each location and checks that the
client leaves the profile's log intact and runs outside the caller's
directory. If a launcher exits with an error, the check prints the
directory where it kept that run's logs.

```bash
just smoke-profiles
```

The CLI comparison runs the committed client and the working tree's
through the same command lines and reports each case whose exit status,
output or created files differ. Use it after changing the CLI. Each run
gets a fresh directory and home; connecting cases use the closed port
127.0.0.1:1. Name a commit or tag to compare with another revision. It
exits with status 1 and shows the differences when any case differs.

```bash
just compare-cli
```

Tests that need a server use [rdptest](../internal/rdptest/rdptest.go).
It answers a client's connection over TLS without NLA through
finalization, gives every static channel the client asks for an ID, and
builds the server's messages and bitmap frames. `rdptest.Handshake`
serves one end of an in-memory connection. `rdptest.Listen` serves a
loopback port for clients that dial on their own, such as the web
viewer's; closing a session's `Raw` connection drops it, and the
client's reconnection arrives as the next session.

Inspect coverage without creating a report file.

```bash
go test -cover ./...
```

## Check connection boundaries

Run these tests from the repository root. They use in-memory connections,
loopback servers and temporary files. They need no remote desktop.

Check that shutdown unblocks a reader waiting for [drive queue space](../client_drive_test.go)
and a [writer waiting on a peer](../client_write_test.go). The same
run checks that the client discards [late packets](../client_read_test.go)
and keeps [pending input](../client_input_lifetime_test.go) on its
original connection.

```bash
go test -count=1 -run \
  '^Test(DriveQueue|SessionWrite|PacketAtShutdown|PendingInput|WheelConnection)' .
```

Check [interrupts during startup](../client/stop_test.go) and
[viewer settings](../client/desktop_size_test.go). The tests call the
CLI signal handler directly and leave other processes alone.

```bash
go test -count=1 -run \
  '^Test(DirectSetup|SetupFailure|DirectViewerSettings)' ./client
```

On a platform with the race detector, exercise a [resize during tab
startup](../display/web/startup_size_test.go) and [redraws after a
tab falls behind](../display/web/picture_limit_test.go). These tests
run without a browser.

```bash
go test -race -count=3 -run \
  '^Test(ViewerStartup|ResizeDuringAttach|Tab.*Limit|TabSnapshot|RedrawEnds)' \
  ./display/web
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

The repository includes targeted mutation cases. `just test` checks that
each still fits the code ([mutants_test.go](../scripts/mutants/mutants_test.go)):
each list is one non-empty array, as the mutation runner requires, each
case has a `new`, empty to delete its text, its `old` text occurs once in
its file, its name once in its list, and each alternative of its `run`
pattern names a test. [The check's own cases](../scripts/mutants/mutant-list-tests.json)
make sure it refuses the lists the runner refuses. When a change edits
the code a case mutates, or renames a test a case runs, update the case
and run it again.

When code moves out of a file, [retarget.py](../scripts/mutants/retarget.py)
points each case at the file that now holds its `old` text and reports
cases that were already stale. From the repository root, this run updates
the lists after a move out of `client.go` into `connect.go` and `mcs.go`;
`--dry-run` reports the new targets without writing.

```bash
python3 -B scripts/mutants/retarget.py client.go scripts/mutants/*.json --into connect.go mcs.go
```

- [Activation cases](../scripts/mutants/activation-tests.json) check the
  negotiated capabilities, packet lengths and redirection fields, and that
  the client decodes each surface codec it lists. An in-memory connection
  captures the client's Confirm Active response.
- [Audio cases](../scripts/mutants/audio-tests.json) check ADPCM block sizes,
  split microphone samples, format changes during sends and shutdown,
  and stereo playback. [The recording tests](../protocol/audin/audin_test.go)
  also fail each opening reply and send from the format callback.
  Both recording and [playback](../protocol/rdpsnd/rdpsnd_test.go)
  tests retry after incomplete offers and failed replies, and check
  [PCM frame sizes and byte rates](../protocol/internal/pcm/format.go)
  that would overflow the wire fields.
- [Bitmap cases](../scripts/mutants/bitmap-tests.json) check surface limits,
  NSCodec row padding and ClearCodec layers, glyphs and column caches.
- [Bulk compression cases](../scripts/mutants/bulk-tests.json) check MPPC
  dictionary limits and literal runs, ZGFX package tags, sizes and buffer
  reuse, bit counts and overlapping matches. The [graphics channel test](../client_channels_test.go)
  replays a drawing command after an incomplete message and checks recovery
  on a new channel.
- [Client and protocol cases](../scripts/mutants/client-protocol-tests.json)
  cover profile flags, frame acknowledgements, camera samples and Unix baud rates.
- [Clipboard cases](../scripts/mutants/cliprdr-tests.json) check request
  ordering, failed transfers, the sharing toggle and bitmap conversion
  with an in-memory channel, and that a copy replaces the whole local
  clipboard, lists name only what is held and go out in order after
  Monitor Ready, a remote copy clears the local data, a reconnect keeps
  the clipboard state, and the viewers request what they can place. They
  also check which byte of a 32-bit bitmap is alpha and where its masks
  put the colors, text that ends at its NUL, and the line breaks read
  from the local clipboard. They check that a wait for the server to take
  an offer ends on its reply, that one copy offers text and image
  together, that a new Monitor Ready, a local copy and a request's
  timeout each clear the requests that would otherwise wait forever, and
  that the client keeps a copy reported before its callback is set.
  The [file tests](../protocol/cliprdr/files_test.go) check negotiation,
  approval, file descriptors, out-of-order reads, queue limits and a
  clipboard change during a blocked read. The [client tests](../client_channels_test.go)
  check the four scancodes for an approved paste on both input paths.
- [Display cases](../scripts/mutants/display-tests.json) cover pixel conversion,
  monitor clipping and WebSocket frames, and the clipboard helpers: the
  Wayland text types, the helpers detected, and the messages that mean
  nothing is copied. Clipboard tests on Linux and macOS use temporary
  helper programs and leave the system clipboard untouched.
  [Linux file-list cases](../display/clipboard_files_linux_test.go) cover
  file-manager formats, cut markers and a change of clipboard owner.
- [EGFX cases](../scripts/mutants/egfx-tests.json) check surface and cache
  copies, bitmap row strides, progressive tile reuse and H.264 frame delivery.
  The [frame tests](../protocol/egfx/ack_test.go) pause copying and fill
  the reply queue to check when acknowledgements arrive and in what order.
  [Client tests](../client_channels_test.go) force a write failure and check
  the reported error and automatic reconnection.
- [GUI dialog cases](../scripts/mutants/gui-dialog-tests.json) check the
  [dialog](../display/gui/dialog_test.go) a single window shows when its
  connection drops or its session ends: its text, countdown and plain
  reasons, keys that cannot cancel a reconnect, its key grace, clicks
  that must begin and end on a button, which end of a session it keeps,
  its layout, and that Cancel stops the reconnect before it dials. The
  [window test](../display/gui/dialog_window_test.go) checks the dimmed
  last frame and each way of closing it. The
  [drop tests](../display/gui/file_drop_test.go) check review pages,
  clipped names, cancellation and the first paste after approval.
  Run them like the window cases.
- [GUI retry cases](../scripts/mutants/gui-retry-tests.json) check
  [Retry](../display/gui/retry_test.go) in the single window: which ends
  offer it, the default button, a failed and a canceled attempt, what the
  new session takes over from the old one, the sound of several sessions
  with one audio context, and the CLI's messages. Run the list with
  `GOFLAGS=-tags=gui`. The
  [window test](../display/gui/retry_window_test.go) retries in a real
  window; it saves pictures when `GOPHER_RDP_SCREENSHOTS` names a
  directory.
- [Multi-monitor dialog cases](../scripts/mutants/gui-multi-tests.json)
  check the same for [several windows](../display/gui/brokerdialog_test.go):
  what each window hears, which one has the dialog, that both windows
  asking for Retry start one session, its layout, a cancel and what the
  windows drop of the old session. Run the list with
  `GOFLAGS=-tags=gui`. The
  [window tests](../display/gui/multi_window_test.go) retry in two real
  windows and close the primary one.
- [GUI form cases](../scripts/mutants/gui-form-tests.json) check the
  connection form's editing and selection, click positions, focus order,
  address parsing, size limits, password masking, layout and messages.
  Add `-tags gui` to `go test`.
- [GUI input cases](../scripts/mutants/gui-input-tests.json) check the
  [file paste](../display/gui/file_paste_test.go) through approval,
  rejection, a newer copy and the peer's requests for both files. They
  also check the viewers' shared [input handling](../display/gui/input_test.go),
  including key
  repeat, wheel steps, UTF-16 units for typed characters, the resize
  debounce, when the lock keys go to the session and which modifiers
  make keys shortcuts in Unicode mode, when the desktop viewers offer the
  local clipboard and that a paste waits for the server to take it, and
  the broker's signed pointer positions, back and forward buttons, short
  messages, Pause and lock key forwarding,
  shared clipboard text, its request for the lock keys after a
  reconnect, the window protocol's field limits and message
  lengths, the child windows' log file and log groups, audio
  conversion, and the [single window's state](../display/gui/session_state_test.go)
  when its session ends before it attaches. The
  [window queue tests](../display/gui/broker_overflow_test.go) check
  paint and pipe byte limits, ordered redraws and release on exit.
  Add `-tags gui` to `go test`.
- [GUI input queue cases](../scripts/mutants/gui-input-queue-tests.json)
  check the single-window viewer's [input queue](../display/gui/input_queue_test.go)
  during a stalled write. The window stays responsive, adjacent pointer
  moves and resizes coalesce, and a full queue keeps releases for accepted
  presses. The tests also check that reconnects discard old events and
  held keys and buttons, and that the worker stops on close and
  `SessionDone`. Run the list with `GOFLAGS=-tags=gui`.
- [GUI stall cases](../scripts/mutants/gui-stall-tests.json) check the
  notice the desktop viewer draws over a connection that stopped
  answering, the broker's message to its windows and, in real windows,
  the grey picture under the notice and its end. Run the list with the
  [GUI mutation command](#run-a-gui-mutation-case).
  `GOPHER_RDP_SCREENSHOTS` saves the windows' pictures.
- [GUI window cases](../scripts/mutants/gui-window-tests.json) check bitmap
  placement and clipping, key and mouse flags, drags past the window's
  edge, surrogate pairs and shortcuts in Unicode mode, the order of
  shortcut keys that arrive together, quick taps, the ISO key, Pause and Break, the wheel's direction, the back and forward buttons,
  the lock keys after focus
  changes and reconnects with held keys and buttons pressed again, resize
  requests and disconnects in a child viewer window, and typing over
  selections, clicks and double clicks, Ctrl+A, Shift+Tab, retries, the
  session taking over and Escape in the connection form. They also check extended
  keys, F12 forwarding, the pointer, the debounced resize requests, the
  system pointer shown while disconnected, the pixels drawn for a
  pointer with clear pixels, cached pointers' images and the bound of a
  child's pointer cache, the single window's screen when it opens,
  after a reactivation and after reconnects at the same and another
  size, ordinary updates mixed with the graphics channel's, that an
  ordinary update copies only the area it changed to the screen, that
  SIGINT [ends the program](../client/interrupt_window_test.go) with one
  window, with two and with the connection form, and the
  Right Ctrl+F4
  disconnect shortcut in both desktop viewers. Use the [GUI mutation command](#run-a-gui-mutation-case)
  below for individual cases.
- [H.264 cases](../scripts/mutants/h264-tests.json) check which pixels an
  update paints, decoder lifetimes, when the client offers H.264, what a
  viewer that joins a running session gets, and the startup check. The
  OpenH264 tests skip without the library.
  [h264-testclip.py](../scripts/h264-testclip.py) remakes the clips that
  the check decodes. It needs ffmpeg with libx264.
- [GUI keyboard grab cases](../scripts/mutants/gui-keyboard-grab-tests.json)
  check how the desktop viewers find their window, grab and release the
  keyboard as focus, the session and `-grab-keyboard` require, and hand
  grabbed keys back, plus the child windows' init message. Run them like
  the window cases.
- [MCS cases](../scripts/mutants/mcs-tests.json) check BER and GCC lengths,
  UTF-16 fields, monitor coordinates, channel IDs, packet framing and the
  color depth fields of the client core data. The [layout tests](../client_layout_test.go)
  check the desktop bounds before the first write and capture all 16
  monitors on reconnect. The [block length tests](../protocol/mcs/length_test.go)
  call the encoders directly to reach sizes the client rejects earlier.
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
  and the order's bounds, the brush rows, colors and origins it uses, and
  that bitmap updates, orders and the glyphs and fragments they store
  reach the framebuffer without a bitmap callback.
  [FuzzBlit](../client_draw_fuzz_test.go) compares six orders with a
  per-pixel model of the framebuffer.
- [Bitmap update cases](../scripts/mutants/client-bitmap-tests.json) check
  uncompressed row order and padding, cropping, color depth conversion,
  and framebuffer reads and writes across every edge of the screen,
  among them the [top-down copy of one rectangle](../framebuffer_test.go).
  [FuzzBitmapRects](../client_bitmap_fuzz_test.go) checks that a bitmap
  changes nothing outside its destination.
- [Surface command cases](../scripts/mutants/client-surface-tests.json)
  check [Set and Stream Surface Bits](../client_surface_test.go): skipping
  the optional 24-byte extended bitmap header, acknowledging trailing
  frame markers, converting uncompressed 32-bit BGRX and lower color
  depths to opaque RGBA, paletted 8-bit delivery, and NSCodec opacity.
- [Input and resize cases](../scripts/mutants/client-input-tests.json)
  check how mouse, wheel and refresh positions are clamped, the wheel's
  events of two clicks, the gap between them and their limit, the requested
  size on reconnect, the box a multi-monitor layout spans, the
  layout a [replacement connection](../client_layout_test.go) announces
  after a multi-monitor resize, the Pause sequence and lock keys'
  Synchronize event the client sends, and the back and forward buttons'
  extended mouse events and sideways wheel turns, which the client sends
  only to a server that announces them and announces in its own input
  capabilities. The [pending input tests](../client_input_lifetime_test.go)
  lose or replace the connection with an event waiting for the writer
  or between two events of one wheel turn.
- [Fast-path input cases](../scripts/mutants/fastpath-input-tests.json)
  check fast-path input capability advertisement, `TS_FP_INPUT_PDU` event
  and length framing (including 1-byte vs 2-byte length boundaries, inline
  vs explicit `numEvents` and `sigOff` offsets), `EncryptFastPathInPlace`
  MAC and key updates, client routing across `INPUT_FLAG_FASTPATH_INPUT`
  and `INPUT_FLAG_FASTPATH_INPUT2`, Standard RDP Security encryption, wide
  scancode fallback, Pause staying on the slow path and slow-path
  fallback.
- [Connection cases](../scripts/mutants/client-connect-tests.json) check
  the order of TLS and CredSSP retries, the TLS-only and legacy fallbacks,
  refused credentials, certificate checks, the TLS time limit and that
  every failed attempt closes its connection. The
  [tests of required TLS](../client_require_tls_test.go) check that
  nothing follows the request to a server that avoids TLS. The
  [tests of changed requests](../client_requested_protocols_test.go)
  remove NLA on the way to the server and expect a refusal. The
  [monitor tests](../client_layout_test.go) redial without a session
  reset and check which peers receive a layout. The
  [fake server](../client_connect_test.go) runs on a loopback port. The
  [lifetime tests](../client_connect_lifecycle_test.go) use in-memory
  sockets to check duplicate calls during setup, an active session and
  recovery. On Linux they count open drive handles when setup is canceled.
- [Reconnect cases](../scripts/mutants/client-reconnect-tests.json) check
  cancellation during the retry delay, dialing and setup, including
  resize. The [tests](../client_reconnect_test.go) use in-memory sockets
  and a simulated clock to close the client on either side of the final
  handshake and check which callbacks run.
- [Backoff cases](../scripts/mutants/reconnect-backoff-tests.json) check
  each attempt's wait, number, limit and cause, the last cause on
  exhaustion and the CLI's attempt lines and default limit. The
  [tests](../client_backoff_test.go) compare each announced wait with the
  simulated time until the next dial.
- [Web stall cases](../scripts/mutants/web-stall-tests.json) check that
  open and new tabs hear of a connection that stopped answering and,
  with `GOPHER_RDP_BROWSER`, that the page turns the picture grey under
  a notice that takes no focus or pointer, and what ends that. With
  `GOPHER_RDP_SCREENSHOTS` naming a directory the page test saves a
  picture of it.
- [Web recovery cases](../scripts/mutants/web-recovery-tests.json) check
  that single and multi-monitor browser tabs stay open through a lost
  connection, hear when recovery starts and ends and redraw the desktop,
  that a reconnect keeps the layout and each tab's part of it, and that
  the CLI prints the web session's lines and final reason. The
  [single-tab](../display/web/recovery_test.go) and
  [monitor](../display/web/monitors_test.go) tests run the viewers
  against [rdptest](../internal/rdptest/rdptest.go)'s loopback server.
  The [startup tests](../display/web/startup_size_test.go) change the
  resolution while the viewer attaches and while the first size message
  is still going out. The [CLI](../client/desktop_size_test.go) and
  [desktop](../display/gui/startup_size_test.go) checks exercise the
  saved settings and the screen size on initial connection and Retry.
- [Browser page cases](../scripts/mutants/web-browser-tests.json) check
  that the page releases held keys and buttons when it loses focus and
  releases a shortcut's letter once, even if its modifier came up first.
  They cover drag moves without button flags, releases outside the
  canvas, proportional wheel steps, and Back and Forward without local
  navigation. Keyboard cases cover the ISO, Brazilian and Japanese keys,
  Pause and Break, emoji and composed text in Unicode mode, pasting
  changed text and restoring held input after a lock sync. The
  [recovery checks](../display/web/browser_recovery_input_test.go)
  also exercise input before the socket opens and in the second before
  the reconnect dialog appears. Other cases check the pointer's hotspot
  in the image's own pixels and how a single decoder reads all H.264
  pictures. They check which pictures the page shows and where.
  Set `GOPHER_RDP_BROWSER` to a Chromium binary to run them.
  The tests skip without it.
- [Browser dialog cases](../scripts/mutants/web-dialog-tests.json) check
  the look, words and size of the browser's dialogs and display list, the
  picture behind them, the token in the list's links and button, and that
  their colours are the desktop viewer's. They also check the countdown,
  the keys at the dialog and Cancel, and in the
  [status tests](../display/web/status_test.go) which attempts and reasons
  reach the tabs, that a late cancel changes nothing and that the session's
  end waits for the tab's last message.
- [Web retry cases](../scripts/mutants/web-retry-tests.json) check Retry
  in the [viewers](../display/web/retry_test.go), on the page and in the
  [CLI](../client/web_test.go): which ends offer it, that several clicks
  connect once, a cancel, a page that leaves meanwhile, a second tab that
  takes over, `-exit-on-disconnect` and the exit code. Run this list and
  the previous one with `GOPHER_RDP_BROWSER` and `GOFLAGS=-tags=gui` set. The
  [tests](../display/web/browser_dialog_test.go) save a picture of each
  dialog when `GOPHER_RDP_SCREENSHOTS` names a directory.
- [xrdp cases](../scripts/mutants/xrdp-tests.json) plant faults in the
  client's drawing, fast-path key, Pause, lock key, wheel, back and
  forward button, clipboard text and image and pointer transparency code that
  the xrdp tests must catch. Run them with `GOPHER_RDP_XRDP=1` once
  `just test-xrdp` has built the image.
- [Windows cases](../scripts/mutants/windows-tests.json) plant faults in
  the client's drawing, fast-path key, Pause, lock key, wheel and back
  and forward button code and in its clipboard text and image code that
  the Windows tests must catch, with one that leaves out the first,
  empty format list, after which Windows announces no copy, and
  [Windows page cases](../scripts/mutants/windows-page-tests.json) faults
  in the web viewer's page: the ISO key, the lock keys, Ctrl+Pause, the
  back and forward buttons and inserted text, and
  [Windows window cases](../scripts/mutants/windows-window-tests.json)
  faults in the desktop viewer: the ISO key, Pause, the lock keys,
  File Explorer's Forward button, Unicode mode, the clipboard both ways,
  the approval of files and their contents. Run the window cases with the
  [GUI mutation command](#run-a-gui-mutation-case). Run them with
  `GOPHER_RDP_WINDOWS` naming the machine's `windows.conf`, the page
  cases also with `GOPHER_RDP_BROWSER`, while the machine runs. The xrdp
  page list's drag fault is left out: Windows takes a pointer move that
  carries a button's flag as a move, so the drag still ends where it
  should.
- [KRDP window cases](../scripts/mutants/krdp-window-tests.json) and
  [KRDP page cases](../scripts/mutants/krdp-page-tests.json) plant
  faults in the desktop viewer's and the page's back and forward button
  code that the Dolphin and Firefox tests must catch. The window list
  also takes the stall watcher out of a session whose network the test
  cuts. Both lists keep a viewer's reconnect dialog open after the
  client is back and lose the click that follows it. Run them with
  `GOPHER_RDP_KRDP_IMAGE` naming the local KDE image, the window cases
  with the [GUI mutation command](#run-a-gui-mutation-case) and the page
  cases with `GOPHER_RDP_BROWSER`.
- [KRDP library cases](../scripts/mutants/krdp-tests.json) make the
  client lose Forward after a reconnect and ignore the mouse for the
  new connection's first 200 ms, which the library's reconnect and
  input gap tests must catch. Run them with `GOPHER_RDP_KRDP_IMAGE`.
- [KRDP relay cases](../scripts/mutants/krdp-relay-tests.json) check
  the relay of the reconnect tests without Docker: a cut that leaves
  the client's or the desktop's end open, and a relay that takes no
  connection after the cut.
- [xrdp page cases](../scripts/mutants/xrdp-page-tests.json) and
  [xrdp window cases](../scripts/mutants/xrdp-window-tests.json) plant
  faults in the web viewer's page and in the desktop viewer that the
  viewers' tests against xrdp must catch: drag moves, the ISO key, the
  lock keys, Unicode mode and the desktop viewer's clipboard, both ways
  and across a reconnect. On Linux amd64 and arm64 the
  [file drop test](../display/gui/file_drop_linux_test.go) sends X11
  drops and checks Cancel, Share and the paste keys. Without FUSE,
  it checks the name xrdp decoded in its session log. The simulated
  peer tests check the bytes independently. The [file paste test](../display/gui/file_paste_linux_test.go)
  checks that the session receives one V after approval and both file
  names from the X11 clipboard. Run the page cases with
  `GOPHER_RDP_XRDP=1` and `GOPHER_RDP_BROWSER` set, and the window
  cases with `GOPHER_RDP_XRDP=1` through the
  [GUI mutation command](#run-a-gui-mutation-case).
- [Session cases](../scripts/mutants/client-session-tests.json) check
  the two completion channels, callback order and cleanup after failed
  attempts. The [local peer](../client_session_test.go) sends a distinct
  pixel after each of two recoveries. Other tests hold a bitmap callback
  or a heartbeat timeout open across the next retry. The
  [read tests](../client_read_test.go) pause a complete packet while
  the connection ends. They cover setup, the active session and the
  nested reads during reactivation. The
  [write tests](../client_write_test.go) keep frames arriving while
  the peer stops reading, expire a partial packet with another sender
  waiting and complete a new TLS handshake after a timeout. On Linux the
  [quiet server](../heartbeat_linux_test.go) says nothing and then drops
  what the client sends.
- [Stall cases](../scripts/mutants/client-stall-tests.json) check on
  Linux that a [sending client](../stall_linux_test.go) reports a server
  whose computer stops acknowledging after its limit and not before, the
  recovery and the connection's end, and how the
  [wait is counted](../stall_test.go) for busy and idle connections.
- [Refusal cases](../scripts/mutants/client-refusal-tests.json) check
  that certificate and credential refusals, unsupported monitor layouts,
  server disconnects and redirects stop retries.
  The [local tests](../client_refusal_test.go)
  count connections, check the error delivered to the application and
  complete a retry after a dropped TLS handshake. `FuzzSessionOutcome`
  checks which Share Data messages signal a server disconnect.
- [Receive path cases](../scripts/mutants/client-receive-tests.json)
  check static virtual channel reassembly and its limits, compressed
  bitmap pixels, history flushes across paths, Share Data lengths before
  and after the Font Map, fast-path fragments, the receive loop's dispatch, the
  pointer cache's bound, and the [current pointer](../client_pointer_test.go)
  a late callback gets, its order with live updates, its reset on
  reconnect and its clear when the session ends.
- [Channel setup cases](../scripts/mutants/client-channels-tests.json)
  check the static channels the client requests and which handler takes
  each dynamic channel. [The tests](../client_channels_test.go) run
  `mcsConnect` against a scripted Connect Response and open channels
  with real Create Requests. They check the channel ID, timestamp and
  packet size in playback training replies after a close, refusal or
  failed Create Response. The [microphone tests](../client_audio_test.go)
  check channel reuse and recording shutdown during reconnect and close.
  The [resize tests](../client_resize_test.go)
  request another layout during reactivation and graphics reset, then
  compare Confirm Active and `OnResize` with the framebuffer. A simulated
  clock checks that only the current connection's timer can trigger a
  reconnect while display control is unavailable. The
  [validation tests](../client_resize_validation_test.go) inspect the
  next Connect Initial after a rejected layout, a failed write and
  a connection loss while capabilities arrive. A device handler that a
  reconnect replaced [sends nothing](../client_drive_test.go) to the new
  connection. The [send tests](../client_channel_send_test.go) hold one
  chunk of a long message in the connection: a key and another channel's
  message pass it, a second message of the same channel waits for the
  whole first, and a message stops when its connection ends.
- [Finalization cases](../scripts/mutants/client-finalization-tests.json)
  check the order in which [the client](../client_finalization_test.go)
  sends its finalization PDUs and reads the server's, the separate limits
  on share and virtual channel PDUs read per step, channel data, Set
  Error Info during finalization and the lock keys, all off, that the
  client sends then. A short write at any of the five steps must stop
  the exchange and preserve the write error.
- [CLI cases](../scripts/mutants/client-cli-tests.json) check how the
  [command line](../client/main_test.go) becomes arguments and options,
  the display count before allocation, the profiles, the log file, the
  profiling server's Host check and the exit status of runs that stop
  before a session. The [destination tests](../client/destination_test.go)
  cover profile switches followed by overrides, decimal port boundaries
  and USB selectors from both sources. Each CLI mutation selects the
  tests it needs. `TestVersionOutput` checks the version on stdout and
  requires empty stderr. The CLI cases also check that `-require-nla`, `-require-tls`
  and `-single-auth-attempt` set [their options](../client/security_test.go)
  from the command line and from a profile, and that SIGINT
  [ends a session](../client/interrupt_unix_test.go) in the terminal and in
  the web viewer with its closing lines. The
  [setup checks](../client/stop_test.go) inject SIGINT and SIGTERM
  directly into the CLI's signal handler. They exercise a pending
  signal, a silent peer and the handoff to a connected session. A
  [held dial](../client_connect_lifecycle_test.go) also checks that
  closing the client cancels setup before a socket exists.
- [Statistics cases](../scripts/mutants/stats-tests.json) check the bytes
  counted for each kind of packet, the [frame times](../stats_test.go) and
  their histogram, also across a reconnect, the frames a web viewer's page
  reports as shown, the times of input events, and the lines that
  [-stats prints](../client/stats_test.go).
- [Option cases](../scripts/mutants/options-tests.json) check the
  defaults `Options.Validate` fills in and what [it refuses](../options_test.go):
  a missing host, out-of-range ports, unsupported scales, monitor
  layouts and redirected devices without a name or a usable path.
- [Reset cases](../scripts/mutants/client-reset-tests.json) check that a
  reconnect [clears every session value](../client_reset_test.go), keeps
  the auto-reconnect cookie, and closes the handlers that hold devices,
  files or goroutines, as `Close` does, ending a paste's clipboard wait.
  Both paths stop a simulated camera during a pending sample request
  and retire the graphics acknowledgement worker.
- [Standard RDP Security cases](../scripts/mutants/sec-tests.json) check
  how [server certificates](../protocol/sec/cert_test.go) are refused:
  key and certificate lengths that run past their data or wrap, bit
  lengths, zero or negative moduli, exponents past 32 bits and short
  server randoms. They also check every byte of the Client Info PDU and
  its length limits. [FuzzDecodeServerCertificate](../protocol/sec/cert_fuzz_test.go)
  checks that any key that decodes can encrypt the client random.
- [Handler lock cases](../scripts/mutants/handler-race-tests.json) check
  that every public method using a channel handler reads it under the
  lock that connection setup and reconnects write it under, and that a
  reconnect clears the framebuffer under the lock that screen reads take,
  the copy of one rectangle among them. The
  [handler](../client_handlers_race_test.go) and
  [framebuffer](../client_framebuffer_race_test.go) tests build only with
  the race detector: run the list with `GOFLAGS=-race`, and the tests
  with `just race`.
- [Licensing cases](../scripts/mutants/client-licensing-tests.json) check
  the MS-RDPELE handshake against [a license server](../client_licensing_test.go)
  with an RSA key: the encrypted pre-master secret, the name blob types,
  the platform ID, the challenge response data, and how each stage ends
  on an alert or an unexpected message.
- [Licensing package cases](../scripts/mutants/lic-tests.json) check the
  [license request decoder](../protocol/lic/lic_test.go)'s length and
  scope count limits, the bytes and 16-bit limits of the client's
  messages and challenge response data, and the key derivation, MAC and
  RC4 against known answers.
  [licensing-kat.py](../scripts/licensing-kat.py) computes those answers
  from the MS-RDPELE formulas, separately from the Go code.
  [FuzzDecodeLicensing](../protocol/lic/lic_fuzz_test.go) runs the
  decoders for the server's licensing messages.
- [Pointer cases](../scripts/mutants/pointer-tests.json) check the
  [pointer decoders](../protocol/pointer/convert_test.go)' size limits,
  mask lengths and hot spot, and every step of the mask conversion
  against hashes of its output for each depth, taken before it was split
  into steps, 32-bit pointers with and without alpha, pointers without
  an AND mask, and the client's
  [slow-path pointer types](../client_receive_test.go).
  [FuzzDecodePointer](../protocol/pointer/pointer_fuzz_test.go)
  checks the size, data and hot spot of every pointer that decodes.
- [Camera redirection cases](../scripts/mutants/rdpecam-tests.json)
  check the [RDPECAM handler](../protocol/rdpecam/rdpecam_test.go)'s
  limit on waiting sample requests, the device announcement and stream
  list bytes, the media type the server chooses, the frame rate given to
  the browser and stopping. [FuzzProcessPDU](../protocol/rdpecam/rdpecam_fuzz_test.go)
  checks the replies to arbitrary server messages.
- [Packet framing cases](../scripts/mutants/framing-tests.json) check dynamic
  channel fragments, monitor layouts, fast-path updates, TPKT writes and
  X.224 negotiation with in-memory transports. The
  [channel tests](../protocol/dvc/dvc_test.go) try to reuse a live ID
  during reassembly and overlap a local close with a Create Response. The
  [display tests](../protocol/disp/disp_test.go) check both area factors,
  large products and the pixel limit after normalizing each monitor.
- [PPM cases](../scripts/mutants/ppm-tests.json) cover pixel output and write
  and close failures.
- [Hex log attribute cases](../scripts/mutants/sloghex-tests.json) check
  the [hex helpers](../util/sloghex_test.go)' text and that they format
  only when a handler writes the record.
- [RemoteFX cases](../scripts/mutants/rfx-tests.json) check tile ordering,
  cache updates, stream lengths, coefficient decoding and pixel colors.
- [RLE cases](../scripts/mutants/rle-tests.json) check interleaved run
  lengths, foreground masks, planar scanlines, chroma and buffer reuse.
- [Linux USB cases](../scripts/mutants/usb-tests.json) check the ioctl
  arguments, interface selection and claim fallback with simulated devices.
- [USB redirection cases](../scripts/mutants/urbdrc-tests.json) check how
  [the URBDRC handler](../protocol/urbdrc/transfer_test.go) splits a
  transfer request into its URB, `OutputBufferSize` and OUT data, the
  control, bulk and isochronous size limits on both sides of each
  boundary, the completion and isochronous result layouts, the
  configuration and interface result limits, the sysfs address parsing
  and the ADD_DEVICE strings. [FuzzTransferRequest](../protocol/urbdrc/transfer_fuzz_test.go)
  checks the completions and device requests for arbitrary transfer
  requests, and `FuzzReadMSUSBConfig` the configuration reader.
- [Port redirection cases](../scripts/mutants/rdpdr-port-tests.json)
  check [serial and parallel ports](../protocol/rdpdr/port_linux_test.go)
  on a pseudo-terminal, including [receive events](../protocol/rdpdr/serial_events_linux_test.go)
  before and during a wait, XOFF and XON during writes, closing a
  paused port, short writes and surplus data, the
  fields of failed replies, the baud rate in the kernel's speed bits, raw mode,
  [aborted reads and writes](../protocol/rdpdr/serial_purge_linux_test.go),
  [flow control and device hang-up](../protocol/rdpdr/serial_settings_linux_test.go),
  [exclusive opens and stale file IDs](../protocol/rdpdr/port_id_linux_test.go),
  closing ports with the handler, the
  order, limits and cancellation of [queued writes](../protocol/rdpdr/port_queue_linux_test.go)
  and [pending reads](../protocol/rdpdr/port_reads_linux_test.go),
  and the [Windows settings conversions](../protocol/rdpdr/serial_dcb_test.go),
  which run on every system. The modem tests check the numeric mode
  values in both directions. A pseudo-terminal cannot verify physical
  DTR and RTS transitions.
  [FuzzSerialIRP](../protocol/rdpdr/port_fuzz_linux_test.go) checks the
  reply to any request to an open serial port.
- [Printer cases](../scripts/mutants/rdpdr-printer-tests.json) check the
  [printer](../protocol/rdpdr/printer_requests_test.go)'s cap on print
  data held in memory, the IPP timeout and attribute lengths, the fields
  of failed replies, the job limit, the announce data, and
  [delivery](../protocol/rdpdr/printer_delivery_test.go): the names of
  saved jobs, the status of a job's close, incomplete writes, printer
  addresses and which IPP replies confirm a job. The [queue tests](../protocol/rdpdr/printer_queue_test.go) cover the
  order of jobs, their limits and shutdown. `FuzzPrintJobReply` runs the reply check on arbitrary data.
- [Drive redirection cases](../scripts/mutants/rdpdr-drive-tests.json)
  check [the drive](../protocol/rdpdr/drive_irp_test.go)'s create
  dispositions, the open file limit, the fields of failed replies, offset
  limits, rename collisions, [open files across renames](../protocol/rdpdr/drive_identity_test.go),
  [sharing modes](../protocol/rdpdr/drive_share_test.go),
  [file locks](../protocol/rdpdr/drive_lock_test.go),
  [incomplete requests](../protocol/rdpdr/drive_lengths_test.go),
  search patterns, [the shared directory search limit](../protocol/rdpdr/drive_listing_test.go),
  the order and status of search results, FILETIME conversion, and
  [the RDPDR handler](../protocol/rdpdr/rdpdr_core_test.go)'s device
  order, printer ports, printer cache lengths and capability response.
  [FuzzDriveIRP](../protocol/rdpdr/rdpdr_fuzz_test.go) checks the reply
  to any drive request, and `FuzzProcessPDU` the handler's messages.
- [Drive queue cases](../scripts/mutants/rdpdr-queue-tests.json) check
  that a drive's requests run [off the reader](../protocol/rdpdr/queue_test.go)
  and in order, with a copy of their data, the limits on waiting requests
  and their bytes, what closing does to waiting and running requests
  and to the device, and what the handler then logs about the queue's
  use. [Connection loss](../client_drive_test.go) interrupts both
  queue limits, and the worker skips queued requests even during the
  retry delay. The cases also check, with [a FIFO that waits for a
  writer](../client_drive_unix_test.go), that a session draws during a
  drive request and closes while one waits.
- [Smart card cases](../scripts/mutants/rdpdr-scard-tests.json) check
  [the smart card device](../protocol/rdpdr/scard_fixes_test.go)'s
  replies to failed calls, buffer sizes, wire lengths, reader names,
  wait limit and backend shutdown. A [simulated reader](../protocol/rdpdr/scard_wait_test.go)
  holds a transaction while other requests arrive. The tests check
  ordering, context cancellation, cleanup of late acquisitions and
  sends across shutdown. The cases also check
  [the pcsc-lite backend](../protocol/rdpdr/scard_pcsclite_test.go)'s
  protocol version, timeouts, cancellation, reader name and reply
  lengths and reader state rules against a stand-in for pcscd. Run the
  [32-bit case](../scripts/mutants/rdpdr-scard-386-tests.json) as a
  32-bit build (`GOARCH=386`), where its length wraps.
  [FuzzScardIOCTL](../protocol/rdpdr/scard_fuzz_test.go) checks the
  reply to any smart card call.
- [Web cases](../scripts/mutants/web-tests.json) cover control messages,
  reporting of failed page writes, and the back and forward buttons and
  sideways turns, which fail quietly on a server without them.
- [Viewer cases](../scripts/mutants/web-viewer-tests.json) check microphone
  conversion, clipboard image ownership and waits for the server to take
  an offer, keyboard, Pause, lock key and wheel events, display sizes,
  frame encoding and that a full pointer queue keeps the newest update.
  The [picture queue tests](../display/web/picture_limit_test.go)
  share a small limit across video and bitmap data, reconstruct a tiled
  redraw and check that replacing a tab releases its pictures.

In a disposable copy, run the named package with the case's `run` filter.
Confirm the test passes first. Replace `old` with `new` once in `file`,
then repeat the test. Confirm it fails on the intended assertion. A build
error leaves the case unverified. Start each case from an unchanged copy.

### Run a GUI mutation case

From the root of a disposable copy, run the case's exact `package` and
`run` filter before and after the edit. For example, check the broker's
disconnect message on a fresh private display.

```bash
go test -count=1 -race -tags gui \
  -exec "'$PWD/scripts/gui-window-test.sh' --exec" \
  -run '^TestBrokerDisconnect$' ./display/gui
```

The `--exec` mode runs the test binary in its package directory and
preserves its arguments and exit status. Use the same launcher for both
the window and keyboard grab lists. The regular `just test-window` recipe
selects only tests whose names end in `Window`, so it skips cases such
as `TestBrokerDisconnect`.

## Resources

- [Contribution guide](../CONTRIBUTING.md)
- [dockur/windows](https://github.com/dockur/windows), the image that runs the Windows test machine
- [Go command reference](https://pkg.go.dev/cmd/go)
- [Go race detector](https://go.dev/doc/articles/race_detector)
