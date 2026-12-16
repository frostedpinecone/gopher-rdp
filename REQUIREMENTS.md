# Build and runtime requirements

Use a checkout containing [go.mod](go.mod). Its `go` directive specifies
the minimum Go toolchain. The first build may need network access to fill
the Go module cache. Run the commands below from the repository root.

| Target | Build | Runtime |
| --- | --- | --- |
| Go library | Go toolchain | No viewer required |
| Web or headless client | Default build, can use `CGO_ENABLED=0` | Browser on the client computer for web mode |
| Desktop client | Add the `gui` build tag for Ebitengine | Working desktop session with graphics support |
| Device integration | See [compatibility](docs/compatibility.md) | Local device access and a server that accepts the channel |

A live session needs a reachable RDP server, permission to sign in and a
[private profile](docs/configuration.md#private-session-file). The builds,
help command and offline Go examples work without a server.

## Linux and macOS

Use a POSIX shell. Choose one build. The output directories include the
target OS and architecture so different builds can coexist.

Build the web and headless client and print its help without starting a session.

```bash
viewer="bin/$(go env GOOS)-$(go env GOARCH)/gopher-rdp-web$(go env GOEXE)" && \
CGO_ENABLED=0 go build -o "$viewer" ./client && \
"$viewer" -help && \
echo OK;
```

Build a desktop client that can also run the web and headless modes.

```bash
viewer="bin/$(go env GOOS)-$(go env GOARCH)/gopher-rdp$(go env GOEXE)" && \
go build -tags gui -o "$viewer" ./client && \
echo OK;
```

See [Run examples](RUN_EXAMPLES.md) for launch commands. Check the
[Ebitengine requirements](https://ebitengine.org/en/documents/install.html)
for graphics support on your platform. You can use the web build on a
machine without a local desktop, but the viewer listens on loopback.

## Windows PowerShell

Use a native Windows Go installation. Build the web client and print its help.

```powershell
$arch = go env GOARCH
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
$viewer = "bin/windows-$arch/gopher-rdp-web.exe"
go build -o $viewer ./client
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
& $viewer -help
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
Write-Output 'OK'
```

After preparing the [private profile](docs/configuration.md#private-session-file),
start the web viewer and open the complete URL it prints on this computer.

```powershell
$arch = go env GOARCH
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
& "bin/windows-$arch/gopher-rdp-web.exe" -config "$HOME\.config\gopher-rdp\session.conf" -web 8080
```

To use a native window instead, build and launch the GUI variant.

```powershell
$arch = go env GOARCH
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
$viewer = "bin/windows-$arch/gopher-rdp.exe"
go build -tags gui -o $viewer ./client
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
& $viewer -config "$HOME\.config\gopher-rdp\session.conf" -gui
```

## Resources

- [Install Go](https://go.dev/doc/install)
- [Build variants and cross-compilation](docs/development.md)
- [Troubleshooting](docs/troubleshooting.md)
