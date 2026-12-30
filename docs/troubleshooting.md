# Troubleshooting

Start with the last point that worked. For the web viewer, starting a
local HTTP server, loading the page and establishing the RDP connection
are separate steps.

## Startup and configuration

| Symptom | Likely cause | What to check |
| --- | --- | --- |
| `Error: -host is required` | No host was selected | Pass an explicit `-config` path, or add `-gui` to type the computer into the [connection form](gui-viewer.md#connection-form). The tracked sample is commented out. |
| `config file error` | Unreadable file or invalid entry | Check the path, file permissions and [syntax](configuration.md#syntax). |
| `-gui requires a build with GUI support` | The selected binary lacks the GUI build tag | Use the [desktop build](../REQUIREMENTS.md) and launch `gopher-rdp`. |
| `-display requires -web or -gui mode` | Multiple displays were requested in headless mode | Pick a viewer and check the zero-based primary index. |
| `-audio-in is not supported with -gui` | The microphone needs browser capture | Remove `audio-in` from the profile or use the web viewer. |
| `Web server error` with an occupied port | Another process owns the port | Try [a different viewer port](../RUN_EXAMPLES.md#browser). |

## Connecting and displaying a session

| Symptom | What to check |
| --- | --- |
| Browser shows `forbidden` | Use the complete URL printed by the current process on the same computer. A bookmark from a previous launch is stale. |
| Browser opens but never shows a desktop | Check the terminal for a connection failure. A [single-display session](web-viewer.md#open-a-session) can start before the tab connects. Stop the client with Ctrl+C before changing the profile and starting again. |
| The picture turns grey under **The remote computer is not responding…** | The remote computer has not acknowledged what the client sent for two seconds, as when a network or VPN drops or the computer sleeps. It clears when the computer answers. Otherwise the client [reconnects](web-viewer.md#lost-and-ended-connections) after the heartbeat's timeout. |
| `Connection lost, reconnecting...` while the picture was still changing | Look for `writing session packet` in the last error. A server can keep sending frames while a write to it stalls. The [30-second write deadline](library.md#defaults) applies even with the heartbeat off. |
| `connection failed` | Confirm the configured host and RDP port with the server administrator. The local browser port is separate. |
| `the server received another security request than the client sent` | Something between the computers, such as a proxy or an attacker, changed the connection request, or the server repeats it wrongly. Connect without the proxy. If a server does this by itself, report it with its name and version. |
| `authentication failed` | Check account, domain, server sign-in policy and the private profile before retrying. Repeated failures can lock an account. |
| `ntlm seal: MAC verification failed` | The server's reply to the sign-in did not verify. Older builds reported this for servers built on FreeRDP's server library, such as KDE's KRDP: update the client (see [server compatibility](compatibility.md#servers)). Otherwise, record the server software and version for a report. |
| The Windows key or another shortcut also acts on the local desktop | On Linux, give the viewer window the focus and check that `grab-keyboard` is not turned off. With the grab off, KDE Plasma's [window rule](gui-viewer.md#input-and-audio) leaves its global shortcuts to the viewer. |
| Wrong symbols when typing | Compare remote and local keyboard layouts. Try `-keyboard unicode` for typed text. |
| `no local clipboard helper found` | On Linux, install wl-clipboard under Wayland or `xclip` or `xsel` under X11, as [the requirements](../REQUIREMENTS.md#build-and-run) describe. |
| Pasting into the session gives an older copy | Check that `no-clipboard` is off. The viewer waits up to 250 ms for a reply before forwarding Ctrl+V. Even after a reply, [Windows can paste an earlier copy](compatibility.md#servers). Allow time between copies. For commands, paste into a plain text editor and check the text before running anything. |
| `Waiting for the remote clipboard…` stays open | After [approving files](device-redirection.md#send-selected-files), Escape has no effect. If a send is blocked, the dialog can outlast the ten-second wait for a reply. Keep the files unchanged until the transfer ends. |
| Oversized desktop | Compare browser or OS scale with the requested size. Try `-no-dpr` in single-display mode. |
| Wrong colours or a slow picture in the desktop viewer | Try `-no-avc`. If that helps, the [H.264 decoder](gui-viewer.md#h264) is the cause. Include its name and version from the log in a report. |
| Rendering fails after connection | Try `-no-avc`, then test `-no-gfx` separately to isolate the graphics path. |
| Desktop freezes after `ZGFX decompress error` | The client drops later updates on that graphics channel. Reconnect if the server does not open a new channel. |
| Some updates stop with `mppc: waiting for a history flush` | Uncompressed updates can still draw. Compressed updates resume when the server clears the shared history. Reconnect if the display stays stale. |
| Multiple tabs disconnect together | Keep the monitor selection page open. Its control connection owns the session. |
| A redirected device is missing | Check the [platform table](compatibility.md), local permissions, browser permissions and server redirection policy. |
| Linux USB logs show `claim interface` and `device or resource busy` | Another application may already hold one of the device's interfaces. Close it and retry [raw USB redirection](device-redirection.md#raw-usb-on-linux). |
| `no matching USB devices found` with a vendor and product ID | This also appears when the client cannot open any matching device. Check the IDs and device permissions. Select by bus and address to see the individual error. |

## Collect diagnostics

Run from the repository root with the [web binary](../REQUIREMENTS.md)
and your [private session file](configuration.md). This starts a live
viewer and sends selected diagnostics to standard error.

```bash
"bin/$(go env GOOS)-$(go env GOARCH)/gopher-rdp-web$(go env GOEXE)" \
  -config "$HOME/.config/gopher-rdp/session.conf" -web 8080 \
  -log RDP,WEB -log-level debug
```

For a frozen desktop, add `EGFX,PDU,FASTPATH` to the comma-separated
`-log` list. Look for the first decompression or Share Data length error
before repeated messages about waiting for a new stream or a history
flush. See [graphics paths](protocols.md#graphics-paths) for how each
decoder recovers.

For raw USB diagnostics, add `URBDRC` to the list.
Change one option at a time. Include the first relevant error and the
viewer mode in a report. Remove the URL, host, user, credentials and
screen data. Follow the [security policy](../SECURITY.md) for sensitive reports.

## Resources

- [Logging options](cli.md#logging)
- [Connection errors](../errors.go)
- [Compatibility by feature](compatibility.md)
