# Development commands for gopher-rdp. Run `just` to list them.
#
# Builds go to bin/<os>-<arch>/: gopher-rdp is the desktop viewer, which
# also runs the web viewer and the headless CLI, and gopher-rdp-web is the
# same client without the desktop viewer and without cgo.

set minimum-version := "1.56.0"
set default-list

[unix]
set shell := ["sh", "-eu", "-c"]
[windows]
set shell := ["powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command"]

host_os := if os() == "macos" { "darwin" } else { os() }
host_arch := if arch() == "x86_64" { "amd64" } else if arch() == "aarch64" { "arm64" } else { error("Add a Go architecture mapping for this host to the justfile") }
exe := if host_os == "windows" { ".exe" } else { "" }
gui_binary := "bin/" + host_os + "-" + host_arch + "/gopher-rdp" + exe
web_binary := "bin/" + host_os + "-" + host_arch + "/gopher-rdp-web" + exe
just_command := if os() == "windows" { "& '" + replace(just_executable(), "'", "''") + "'" } else { quote(just_executable()) + " --justfile " + quote(justfile()) }

# Build the desktop viewer, which also runs the web viewer and the CLI, for an OS and architecture.
[arg('GOARCH', pattern='^(amd64|arm64|386)$')]
[arg('GOOS', pattern='^(linux|windows|darwin)$')]
[group('build')]
build $GOOS=host_os $GOARCH=host_arch:
    go build -tags gui -trimpath -o 'bin/{{ GOOS }}-{{ GOARCH }}/gopher-rdp{{ if GOOS == "windows" { ".exe" } else { "" } }}' ./client

# Build the web viewer and CLI without the desktop viewer or cgo, for an OS and architecture.
[arg('GOARCH', pattern='^(amd64|arm64|386)$')]
[arg('GOOS', pattern='^(linux|windows|darwin)$')]
[env('CGO_ENABLED', '0')]
[group('build')]
build-web $GOOS=host_os $GOARCH=host_arch:
    go build -trimpath -o 'bin/{{ GOOS }}-{{ GOARCH }}/gopher-rdp-web{{ if GOOS == "windows" { ".exe" } else { "" } }}' ./client

# Build both clients for an OS and architecture.
[group('build')]
build-all GOOS=host_os GOARCH=host_arch: (build GOOS GOARCH) (build-web GOOS GOARCH)

# Build the desktop viewer without optimizations or inlining, for a debugger, into bin/<os>-<arch>/debug/.
[group('build')]
build-debug:
    go build -tags gui -trimpath -gcflags='all=-N -l' -o 'bin/{{ host_os }}-{{ host_arch }}/debug/gopher-rdp{{ exe }}' ./client

# Build both clients with the race detector into bin/<os>-<arch>/race/.
[env('CGO_ENABLED', '1')]
[group('build')]
build-race:
    go build -race -tags gui -trimpath -o 'bin/{{ host_os }}-{{ host_arch }}/race/gopher-rdp{{ exe }}' ./client
    go build -race -trimpath -o 'bin/{{ host_os }}-{{ host_arch }}/race/gopher-rdp-web{{ exe }}' ./client

# Build stripped web viewer and CLI binaries for Linux, Windows and macOS on amd64 and arm64 into dist/.
[group('distribution')]
[unix]
package:
    #!/bin/sh
    set -eu
    mkdir -p dist
    stage="$(mktemp -d dist/.staging.XXXXXX)"
    trap 'rm -rf "$stage"' EXIT
    for target in linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64; do
        goos="${target%/*}" goarch="${target#*/}" ext=""
        [ "$goos" = windows ] && ext=.exe
        echo "building $target"
        CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags='-s -w' \
            -o "$stage/gopher-rdp-$goos-$goarch$ext" ./client
    done
    mv "$stage"/gopher-rdp-* dist/
    ls -l dist/gopher-rdp-*

# Build and start the desktop viewer: the connection form, or the CLI with the given arguments.
[group('development')]
[positional-arguments]
[unix]
run *args: build
    if [ "$#" -eq 0 ]; then set -- -gui; fi; exec './{{ gui_binary }}' "$@"

# Build and start the desktop viewer: the connection form, or the CLI with the given arguments.
[extension('.ps1')]
[group('development')]
[positional-arguments]
[script('powershell.exe', '-NoLogo', '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File')]
[windows]
run *args: build
    $ErrorActionPreference = 'Stop'
    $forward = if ($args.Count -eq 0) { @('-gui') } else { $args }
    $quoted = foreach ($value in $forward) {
        $escaped = [regex]::Replace($value, '(\\*)"', '$1$1\"')
        $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
        '"' + $escaped + '"'
    }
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = Join-Path (Get-Location).Path '{{ gui_binary }}'
    $start.UseShellExecute = $false
    $start.Arguments = $quoted -join ' '
    $child = [Diagnostics.Process]::Start($start)
    try { $child.WaitForExit(); exit $child.ExitCode } finally { $child.Dispose() }

# Build the web viewer and CLI and run it with the given arguments, such as -config FILE -web.
[group('development')]
[positional-arguments]
[unix]
run-web *args: build-web
    exec './{{ web_binary }}' "$@"

# Build the web viewer and CLI and run it with the given arguments, such as -config FILE -web.
[extension('.ps1')]
[group('development')]
[positional-arguments]
[script('powershell.exe', '-NoLogo', '-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File')]
[windows]
run-web *args: build-web
    $ErrorActionPreference = 'Stop'
    $quoted = foreach ($value in $args) {
        $escaped = [regex]::Replace($value, '(\\*)"', '$1$1\"')
        $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
        '"' + $escaped + '"'
    }
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = Join-Path (Get-Location).Path '{{ web_binary }}'
    $start.UseShellExecute = $false
    $start.Arguments = $quoted -join ' '
    $child = [Diagnostics.Process]::Start($start)
    try { $child.WaitForExit(); exit $child.ExitCode } finally { $child.Dispose() }

# Run the tests of every package in the default build.
[group('verification')]
test:
    go test -count=1 ./...

# Run every package's tests as a 32-bit build, which catches values that overflow a 32-bit int.
[env('CGO_ENABLED', '0')]
[env('GOARCH', '386')]
[group('verification')]
test-386:
    go test -count=1 ./...

# Run the tests with the race detector.
[env('CGO_ENABLED', '1')]
[group('verification')]
race:
    go test -race -count=1 ./...

# Run the client's and desktop viewer's tests with the gui build tag; they open no windows.
[group('verification')]
test-gui:
    go test -count=1 -tags gui ./client ./display/gui

# Run the desktop viewer's window tests on a private Xvfb display; flags such as -v or -race go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-window *flags:
    scripts/gui-window-test.sh "$@"

# Run the browser page's tests in headless Chromium, from GOPHER_RDP_BROWSER or PATH; flags such as -v go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-browser *flags:
    browser="${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}"; [ -n "$browser" ] || { echo "test-browser: set GOPHER_RDP_BROWSER or put chromium on PATH" >&2; exit 1; }; GOPHER_RDP_BROWSER="$browser" go test -count=1 -run '^TestPage' "$@" ./display/web

# Play a video through FreeRDP's shadow server (GOPHER_RDP_SHADOW or freerdp-shadow-cli3 from PATH) into the browser page and compare the picture with the server's screen, also in WebKitGTK if its MiniBrowser is installed (GOPHER_RDP_WEBKIT); needs Chromium, Xvfb, ffplay and ImageMagick, and flags such as -v go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-shadow *flags:
    server="${GOPHER_RDP_SHADOW:-$(command -v freerdp-shadow-cli3 || true)}"; [ -n "$server" ] || { echo "test-shadow: set GOPHER_RDP_SHADOW or put freerdp-shadow-cli3 on PATH" >&2; exit 1; }; browser="${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}"; [ -n "$browser" ] || { echo "test-shadow: set GOPHER_RDP_BROWSER or put chromium on PATH" >&2; exit 1; }; webkit="${GOPHER_RDP_WEBKIT:-/usr/lib/webkit2gtk-4.1/MiniBrowser}"; [ -x "$webkit" ] || webkit=; GOPHER_RDP_WEBKIT="$webkit" GOPHER_RDP_SHADOW="$server" GOPHER_RDP_BROWSER="$browser" go test -count=1 -run '^TestShadowPage' "$@" ./display/web

# Open the browser page against KRDP in a private KWin session; needs krdpserver, kwin_wayland, pipewire, wireplumber, spectacle, ffplay and Chromium, and flags such as -test.v go to the test binary.
[group('verification')]
[linux]
[positional-arguments]
test-krdp *flags:
    scripts/krdp-test.sh "$@"

# Check both side buttons, Dolphin and Firefox navigation, the notice of a lost network and automatic reconnect against KRDP in a trusted local Docker image (name:tag) with access to /dev/dri/renderD128.
[group('verification')]
[linux]
[positional-arguments]
test-krdp-buttons image:
    #!/bin/sh
    set -eu
    export GOPHER_RDP_KRDP_IMAGE="$1"
    : "${GOPHER_RDP_KRDP_IMAGE:?supply a local KDE image name and tag}"
    browser="${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}"
    [ -n "$browser" ] || { echo "test-krdp-buttons needs Chromium or GOPHER_RDP_BROWSER" >&2; exit 1; }
    export GOPHER_RDP_BROWSER="$browser"
    result=0
    report=$(scripts/gui-window-test.sh --exec go test -p 1 -tags gui -v -count=1 -timeout=90s \
        -run '^TestKRDP(BackForward(Page|Window)?|(History|Firefox)(Page|Window)|StallWindow|Reconnect(Page|Window)?|InputGap)$' . ./display/web ./display/gui) || result=$?
    printf '%s\n' "$report"
    [ "$result" = 0 ] || exit "$result"
    for test in TestKRDPBackForward TestKRDPBackForwardPage TestKRDPBackForwardWindow TestKRDPHistoryPage TestKRDPHistoryWindow TestKRDPFirefoxPage TestKRDPFirefoxWindow TestKRDPStallWindow TestKRDPReconnect TestKRDPReconnectPage TestKRDPReconnectWindow TestKRDPInputGap; do
        if ! printf '%s\n' "$report" | grep -q "^--- PASS: $test ("; then
            echo "$test did not run to completion" >&2
            exit 1
        fi
    done

# Measure received bytes and frame times of both viewers during a fixed set of actions against KRDP in a private KWin session, in about a minute; needs what test-krdp needs and Xvfb.
[group('verification')]
[linux]
[positional-arguments]
stats-krdp *flags:
    scripts/krdp-test.sh --stats "$@"

# Measure received bytes and frame times of the desktop viewer without the graphics pipeline during a fixed set of actions against FreeRDP's shadow server (GOPHER_RDP_SHADOW or freerdp-shadow-cli3 from PATH), both on Xvfb, in about half a minute; it builds gopher-rdp-stats unless GOPHER_RDP_STATS_BINARY names a viewer, needs ffplay, and flags such as -count go to go test.
[group('verification')]
[linux]
[positional-arguments]
stats-shadow *flags:
    server="${GOPHER_RDP_SHADOW:-$(command -v freerdp-shadow-cli3 || true)}"; [ -n "$server" ] || { echo "stats-shadow: set GOPHER_RDP_SHADOW or put freerdp-shadow-cli3 on PATH" >&2; exit 1; }; binary="${GOPHER_RDP_STATS_BINARY:-}"; if [ -z "$binary" ]; then binary="$PWD/bin/{{ host_os }}-{{ host_arch }}/gopher-rdp-stats"; go build -tags gui -trimpath -o "$binary" ./client; fi; GOPHER_RDP_SHADOW="$server" GOPHER_RDP_STATS_BINARY="$binary" go test -count=1 -v -run '^TestShadowStats$' "$@" ./display/web

# Build the xrdp test server's image and run the client, the browser page (Chromium from GOPHER_RDP_BROWSER or PATH) and the desktop viewer (on Xvfb, with xclip) against it in Docker; GOPHER_RDP_DOCKER_BUILD replaces the build command, and flags such as -v go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-xrdp *flags:
    ${GOPHER_RDP_DOCKER_BUILD:-docker build} -t gopher-rdp-xrdp-test internal/xrdptest/docker
    GOPHER_RDP_XRDP=1 go test -count=1 -run '^TestXrdp' "$@" .
    browser="${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}"; [ -n "$browser" ] || { echo "test-xrdp: set GOPHER_RDP_BROWSER or put chromium on PATH" >&2; exit 1; }; GOPHER_RDP_XRDP=1 GOPHER_RDP_BROWSER="$browser" go test -count=1 -run '^TestXrdpPage' "$@" ./display/web
    GOPHER_RDP_XRDP=1 scripts/gui-window-test.sh -run '^TestXrdp' "$@"

# Start the Windows 11 test VM in Docker (scripts/windows-vm.sh, whose first start downloads and installs the Windows 11 Enterprise evaluation) and run the client, the browser page (Chromium from GOPHER_RDP_BROWSER or PATH) and the desktop viewer (on Xvfb) against it; GOPHER_RDP_WINDOWS_DIR names the VM's folder, and flags such as -v go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-windows *flags:
    scripts/windows-vm.sh up
    GOPHER_RDP_WINDOWS="${GOPHER_RDP_WINDOWS_DIR:-$HOME/VMs/gopher-rdp-windows}/windows.conf" go test -count=1 -run '^TestWindows' "$@" .
    browser="${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}"; [ -n "$browser" ] || { echo "test-windows: set GOPHER_RDP_BROWSER or put chromium on PATH" >&2; exit 1; }; GOPHER_RDP_WINDOWS="${GOPHER_RDP_WINDOWS_DIR:-$HOME/VMs/gopher-rdp-windows}/windows.conf" GOPHER_RDP_BROWSER="$browser" go test -count=1 -run '^TestWindowsPage' "$@" ./display/web
    GOPHER_RDP_WINDOWS="${GOPHER_RDP_WINDOWS_DIR:-$HOME/VMs/gopher-rdp-windows}/windows.conf" scripts/gui-window-test.sh -run '^TestWindows[A-Za-z]*Window$' "$@"

# Run the smart card backend's tests against the installed pcscd, started privately under bubblewrap; flags such as -v go to go test.
[group('verification')]
[linux]
[positional-arguments]
test-pcscd *flags:
    scripts/pcscd-test.sh "$@"

# Vet the packages for an OS, including the files only that OS builds.
[arg('GOOS', pattern='^(linux|windows|darwin)$')]
[env('CGO_ENABLED', '0')]
[group('verification')]
vet $GOOS=host_os:
    go vet ./...

# Lint with golangci-lint for this host, Windows, macOS and the gui build tag, then fail if any run found problems.
[group('verification')]
[unix]
lint:
    #!/bin/sh
    set -u
    tool="$(command -v golangci-lint)" || {
        bin="$(GOFLAGS=' ' go env GOBIN)" || exit $?
        if [ -z "$bin" ]; then
            dirs="$(GOFLAGS=' ' go env GOPATH)" || exit $?
            bin="${dirs%%:*}/bin"
        fi
        tool="$bin/golangci-lint"
    }
    status=0
    echo "linting for {{ host_os }}/{{ host_arch }}"
    "$tool" run ./... || status=1
    for target in windows/amd64 darwin/arm64; do
        echo "linting for $target"
        CGO_ENABLED=0 GOOS="${target%/*}" GOARCH="${target#*/}" "$tool" run ./... || status=1
    done
    echo "linting the gui build tag"
    "$tool" run --build-tags gui ./client ./display/gui || status=1
    exit "$status"

# Lint with golangci-lint for this host and the gui build tag.
[group('verification')]
[windows]
lint:
    $ErrorActionPreference = 'Stop'; \
    $tool = (Get-Command golangci-lint -ErrorAction SilentlyContinue).Source; \
    if (-not $tool) { \
        $settings = go env -json -u=false -w=false -changed=false GOBIN GOPATH | ConvertFrom-Json; \
        if ($LASTEXITCODE) { exit $LASTEXITCODE }; \
        $bin = $settings.GOBIN; \
        if (-not $bin) { $bin = Join-Path ($settings.GOPATH -split ';')[0] 'bin' }; \
        $tool = Join-Path $bin 'golangci-lint.exe'; \
        if (-not (Test-Path -LiteralPath $tool -PathType Leaf)) { [Console]::Error.WriteLine("Missing $tool"); exit 127 }; \
    }; \
    & $tool run ./...; $status = $LASTEXITCODE; \
    & $tool run --build-tags gui ./client ./display/gui; if ($LASTEXITCODE) { $status = $LASTEXITCODE }; \
    exit $status

# List Go files that gofmt would change, and check the justfile's formatting.
[group('verification')]
[unix]
fmt-check:
    files="$(gofmt -l .)"; if [ -n "$files" ]; then printf 'gofmt would change:\n%s\n' "$files"; exit 1; fi
    {{ just_command }} --fmt --check

# List Go files that gofmt would change, and check the justfile's formatting.
[group('verification')]
[windows]
fmt-check:
    $files = gofmt -l .; if ($files) { 'gofmt would change:'; $files; exit 1 }; {{ just_command }} --fmt --check; exit $LASTEXITCODE

# Format the Go files with gofmt and the justfile with just.
[group('development')]
fmt:
    gofmt -w .
    {{ just_command }} --fmt

# Run the full gate: vet for each OS, the tests, the 32-bit tests, then lint and the format check, reporting both.
[group('verification')]
[unix]
check: (vet "linux") (vet "windows") (vet "darwin") test test-386
    status=0; {{ just_command }} lint || status=1; {{ just_command }} fmt-check || status=1; exit "$status"

# Run the full gate: vet for each OS, the tests, the 32-bit tests, then lint and the format check, reporting both.
[group('verification')]
[windows]
check: (vet "linux") (vet "windows") (vet "darwin") test test-386
    {{ just_command }} lint; $status = $LASTEXITCODE; {{ just_command }} fmt-check; if ($LASTEXITCODE) { $status = $LASTEXITCODE }; exit $status

# Sign the web viewer and CLI build in to FreeRDP's shadow server with NLA, and check that a wrong password is refused.
[group('verification')]
[linux]
smoke-nla: build-web
    scripts/nla-shadow-check.sh '{{ web_binary }}'

# Connect the desktop viewer's connection form to FreeRDP's shadow server on Xvfb, keeping screenshots in out (created if missing).
[group('verification')]
[linux]
smoke-form out="": build
    out={{ quote(out) }}; if [ -z "$out" ]; then out="$(mktemp -d)"; else mkdir -p -- "$out"; fi; python3 -B scripts/gui-form-smoke.py --out "$out" --client '{{ gui_binary }}'

# Run both smoke tests against FreeRDP's shadow server.
[group('verification')]
[linux]
smoke: smoke-nla smoke-form

# Check that both smoke tests ignore profiles beside the client and in the caller's directory.
[group('verification')]
[linux]
smoke-profiles: build-all
    python3 -B scripts/smoke-profiles.py '{{ gui_binary }}' '{{ web_binary }}'

# Compare the CLI's exit status, output and files with a build of ref, by default the last commit.
[group('verification')]
[unix]
compare-cli ref="HEAD": build-web
    #!/bin/sh
    set -eu
    src="$(mktemp -d)"
    trap 'rm -rf "$src"' EXIT
    git archive {{ quote(ref) }} | tar -x -C "$src"
    reference="$PWD/bin/{{ host_os }}-{{ host_arch }}/cli-compare/gopher-rdp-web"
    (cd "$src" && CGO_ENABLED=0 go build -trimpath -o "$reference" ./client)
    python3 -B scripts/cli-compare.py "$reference" '{{ web_binary }}'
