# Run examples

Run one block at a time from the repository root. Each block builds the
client with [Just](REQUIREMENTS.md) before starting it. First prepare a
[private session file](docs/configuration.md#private-session-file) with
your host and account. Leave viewer and device options out of that file
when comparing these examples. Each command below starts a real session
or a local viewer for one. Read [connection precautions](docs/security.md)
first.

## Browser

Open the complete URL printed by the client on the same machine. The
[web viewer](docs/web-viewer.md) waits for the browser to provide its size.
Stop the process with Ctrl+C.

Use the default local port, 8080.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web
```

Use another local port if 8080 is occupied.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web 8081
```

Open two displays from a single landing page.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web 8080 -display 2
```

Use the second of three displays as the primary monitor. Indexes start at zero.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web 8080 -display 3,1
```

Request local audio playback and microphone input. Grant browser access
only if you intend to send microphone audio to the remote computer.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web -audio-out -audio-in
```

Request camera redirection using browser capture. This requires a compatible
encoder and your permission to use the camera.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -web -camera
```

## Native window

These examples build and start the [desktop viewer](docs/gui-viewer.md).
Close the window to end a single-window session.

Open the [connection form](docs/gui-viewer.md#connection-form) and enter
the computer and sign-in details there.

```bash
just run
```

Use the default logical window size.

```bash
just run -config "$HOME/.config/gopher-rdp/session.conf" -gui
```

Request a 1920 × 1080 logical window.

```bash
just run -config "$HOME/.config/gopher-rdp/session.conf" -gui 1920x1080
```

Request 150% desktop scaling from the server.

```bash
just run -config "$HOME/.config/gopher-rdp/session.conf" -gui -desktop-scale 150
```

Open one window per monitor and make the first display primary.

```bash
just run -config "$HOME/.config/gopher-rdp/session.conf" -gui -display 2,0
```

## Headless

Omit both viewer flags to connect without a display. The client prints
connection status and waits for disconnection or Ctrl+C.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -auto-reconnect=false
```

Log bitmap update summaries to standard error. Treat logs as private.

```bash
just run-web -config "$HOME/.config/gopher-rdp/session.conf" -log BITMAP -log-level debug
```

## Resources

- [Flag defaults](docs/cli.md)
- [Redirection options](docs/device-redirection.md)
- [Diagnose connection and viewer problems](docs/troubleshooting.md)
