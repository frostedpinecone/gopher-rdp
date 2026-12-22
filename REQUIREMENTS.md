# Build and runtime requirements

Use a checkout containing [go.mod](go.mod). Its `go` directive specifies
the minimum Go toolchain. The first build may need network access to fill
the Go module cache. Run the commands below in the repository.

| Target | Build | Runtime |
| --- | --- | --- |
| Go library | Go toolchain | No viewer required |
| Web or headless client | `just build-web`, without cgo | Browser on the client computer for web mode |
| Desktop client | `just build`, with the `gui` build tag for Ebitengine | Working desktop session with graphics support |
| Device integration | See [compatibility](docs/compatibility.md) | Local device access and a server that accepts the channel |

A live session needs a reachable RDP server, permission to sign in and a
[private profile](docs/configuration.md#private-session-file). The builds,
help command and offline Go examples work without a server.

## Build and run

[Just](https://just.systems/) 1.56 or newer runs the build commands. Run
`just` in the repository to list them. Builds go to `bin/<os>-<arch>/`:
`gopher-rdp` is the desktop client, which can also run the web and
headless modes, and `gopher-rdp-web` leaves the desktop viewer and cgo
out. Just runs the commands with `sh` on Linux and macOS and with Windows
PowerShell on Windows, where they have not been run yet.

Build the web and headless client and print its help without starting a session.

```bash
just run-web -help
```

Build a desktop client that can also run the web and headless modes.

```bash
just build
```

After preparing the [private profile](docs/configuration.md#private-session-file),
start the web viewer and open the complete URL it prints on this computer.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web 8080
```

Open the desktop client's connection form instead.

```bash
just run
```

See [Run examples](RUN_EXAMPLES.md) for more launch commands. Check the
[Ebitengine requirements](https://ebitengine.org/en/documents/install.html)
for graphics support on your platform. You can use the web build on a
machine without a local desktop, but the viewer listens on loopback.

On Linux the desktop client shares the clipboard through command-line
helpers: install [wl-clipboard](https://github.com/bugaevc/wl-clipboard),
which provides `wl-copy` and `wl-paste`, under Wayland, or `xclip` or
`xsel` under X11. Without one it logs a warning and shares no clipboard.
Windows and macOS use their built-in tools.

For H.264 on 64-bit Linux or macOS, the desktop client can use
[OpenH264](https://github.com/cisco/openh264) 2.x. It is optional and loaded
when the client starts, so the build does not need it. Without it the server
uses other codecs. See [H.264 in the desktop viewer](docs/gui-viewer.md#h264).

## Resources

- [Install Go](https://go.dev/doc/install)
- [Install Just](https://just.systems/man/en/packages.html)
- [Build variants and cross-compilation](docs/development.md)
- [wl-clipboard](https://github.com/bugaevc/wl-clipboard) and [xclip](https://github.com/astrand/xclip)
- [Troubleshooting](docs/troubleshooting.md)
