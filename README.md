# gopher-rdp

> [!NOTE]
> This fork is vibecoded. I directed an AI agent to implement changes,
> write tests and update the docs. I recommend using and contributing to the
> [original gopher-rdp project](https://github.com/bouncyball-git/gopher-rdp).

Connect to a Windows desktop from a browser or a native window, or embed an
RDP client in a Go application. The client uses the Go standard library
and `golang.org/x/sys` for platform-specific calls. The optional desktop
viewer uses [Ebitengine](https://ebitengine.org/).

**Keywords/tags** · Go, RDP, remote desktop, WebSocket, Ebitengine, device redirection

**Status** · This fork has known issues in [device redirection](docs/device-redirection.md)
that can cause data loss. Use the experimental viewers with disposable data.

## Quick start

Start with the web viewer. From a checkout of this fork, use the Go version
specified by [go.mod](go.mod) or newer and [Just](https://just.systems/)
1.56 or newer. You need an RDP server you are authorized to use. See
[setup](REQUIREMENTS.md) for the desktop viewer and other builds.

**Before connecting**, use a trusted network and server. The CLI skips TLS
certificate verification and allows legacy negotiation. Read the
[connection precautions](docs/security.md) before entering credentials.

Save a [private session file](docs/configuration.md#private-session-file) at
`~/.config/gopher-rdp/session.conf` with your host and sign-in details.
Keep secrets out of the tracked sample file and command history.

Run this from the repository root to build the client and start the local viewer.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web 8080
```

Open the complete URL printed after **Web viewer at** in a browser on the
same computer. Keep that URL private. The RDP connection starts when the
viewer reports its display size. A listening port alone does not confirm
a successful sign-in. Press Ctrl+C in the terminal to stop the viewer,
even if you [closed the tab during setup](docs/web-viewer.md#open-a-session).

## Choose a client

| Goal | Start here |
| --- | --- |
| Use a browser, microphone or webcam | [Web viewer](docs/web-viewer.md) |
| Use a native window or one window per monitor | [GUI viewer](docs/gui-viewer.md) |
| Run without a display or try another launch option | [Run examples](RUN_EXAMPLES.md) |
| Add RDP to a Go program | [Library guide](docs/library.md) |

The CLI runs headless when neither `-web` nor `-gui` is selected. The
default Go build includes web and headless modes. The `gui` build tag
adds the desktop viewer.

## Features

- Single and multiple monitors, dynamic resizing, DPI scaling and keyboard
  input by scancode or Unicode.
- A connection form in the desktop viewer for the computer and sign-in
  details that flags and the profile leave out.
- RDP graphics pipeline and legacy drawing orders. H.264 is decoded by the
  browser, or by OpenH264 in the desktop viewer where it is installed.
- Clipboard sharing and [file transfers](docs/device-redirection.md#send-selected-files)
  by drag and drop or, on Linux, copy and paste from a file manager.
- Audio playback and optional browser microphone and camera input.
- Directory, printer, serial, parallel, smartcard and Linux USB redirection.
- Connection events, heartbeat monitoring and [automatic reconnection](docs/cli.md#session)
  after a lost connection or a stalled write. On Linux the picture turns
  grey under a notice while the remote computer does not answer.

Availability depends on both ends of a session. Check the
[compatibility matrix](docs/compatibility.md) and
[device guide](docs/device-redirection.md) before enabling redirection.

## Use the Go library

Import `github.com/frostedpinecone/gopher-rdp` as `rdp`. This example
inspects the default display settings without opening a connection.

```go
package main

import (
	"fmt"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

func main() {
	opts := rdp.DefaultOptions()
	fmt.Printf("%dx%d at %d bpp\n", opts.Width, opts.Height, opts.Depth)
}
```

For an actual client, set the host and connection policy, create a client,
register callbacks and call `Connect`. See the [library walkthrough](docs/library.md)
and [Go examples](example_test.go) for the lifecycle and data ownership rules.

## About this fork

This is a fork of [bouncyball-git/gopher-rdp](https://github.com/bouncyball-git/gopher-rdp).
It has its own Go module path. Work here includes library security options
(`RequireNLA`, `RequireTLS`, `VerifyPeerCertificate`, `SingleAuthAttempt`), authenticated
loopback access for the web viewer, drive root confinement, protocol bounds
hardening, and fixes to browser shutdown, audio delivery, camera handling and
configuration parsing. The [changelog](CHANGELOG.md) distinguishes fork
changes from inherited releases.

## Documentation

| I want to… | Guide |
| --- | --- |
| Install prerequisites or build a binary | [Requirements](REQUIREMENTS.md) |
| Save connection profiles or look up a flag | [Configuration](docs/configuration.md) · [CLI reference](docs/cli.md) |
| Understand credential and device access | [Security](docs/security.md) |
| Diagnose an error, blank viewer or frozen desktop | [Troubleshooting](docs/troubleshooting.md) |
| Follow a connection through the code | [Architecture](docs/architecture.md) · [Protocols](docs/protocols.md) |
| Build, test or contribute a change | [Development](docs/development.md) · [Contributing](CONTRIBUTING.md) |

For a sensitive report, follow the [security policy](SECURITY.md).

## License

[MIT](LICENSE), copyright the gopher-rdp contributors.

## Resources

- [Microsoft Remote Desktop Protocol overview and specification](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-rdpbcgr/)
- [Go documentation](https://go.dev/doc/)
- [Ebitengine platform requirements](https://ebitengine.org/en/documents/install.html)
