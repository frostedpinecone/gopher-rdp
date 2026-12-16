# Desktop viewer

Use the native viewer for a desktop window with local input and optional
audio playback. The desktop client includes the web and headless modes.

## Open a window

Build the [GUI variant](../REQUIREMENTS.md) and choose a
[native window example](../RUN_EXAMPLES.md#native-window). The binary
must include the `gui` tag. Adding `-gui` at launch only selects a
viewer already present in the binary.

The client connects to the server before opening the window. Check the
terminal if the window never appears. Close a single viewer window to
disconnect. Sign out in the remote OS first if you need to end the login.

## Size and scaling

`-gui 1920x1080` requests a logical window size. In single-window mode
a device pixel ratio of 2 requests a 3840 × 2160 remote surface for that
window. Use `-no-dpr` to keep a one-to-one relationship between logical
window dimensions and the requested remote size.

`-desktop-scale` changes the DPI request sent to the server. It affects
remote UI scaling independently of the local pixel ratio. The default
image filter is nearest-neighbor. Try `-interpolate` if scaled edges
look too sharp.

## Multiple windows

`-display N,P` starts one window per monitor. The zero-based primary
index `P` must be less than the monitor count `N`. The client arranges
the monitors left to right and shifts the primary to the origin. A
broker shares the remote session with the viewer processes.

## Input and audio

Use `-keyboard unicode` when the local layout should determine typed
characters. Use `-audio-out` for playback. The CLI rejects `-audio-in`
with `-gui`. Use the [web viewer](web-viewer.md) for a microphone or camera.

## Resources

- [Desktop implementation](../display/gui/)
- [Ebitengine installation and platform notes](https://ebitengine.org/en/documents/install.html)
