# Desktop viewer

Use the native viewer for a desktop window with local input and optional
audio playback. The desktop client includes the web and headless modes.

## Open a window

Build the [GUI variant](../REQUIREMENTS.md) and choose a
[native window example](../RUN_EXAMPLES.md#native-window). The binary
must include the `gui` tag. Adding `-gui` at launch only selects a
viewer already present in the binary.

With a host and password, the client connects to the server before
opening the window. Check the terminal if the window never appears.
Close a single viewer window to disconnect. Sign out in the remote OS
first if you need to end the login.

## Connection form

Start a single-window viewer with `-gui` and no host or no password,
and the window opens with a connection form instead. Flags and the
`-config` profile fill in what they provide, and the form waits for you.
Type the computer as a name or address. If you supplied only a port,
the form shows a selected suffix such as `:3391`. Type a name over it
to use that port, or type `desk:3392` to choose another. If the form
starts with a full address such as `old:3391`, keep the suffix when
editing the name to keep the port. Replacing the whole address with
a bare name uses 3389. Ports are decimal, so `desk:04000` uses 4000.

Press Enter or click **Connect**. An error appears under the
form, so you can correct it and try again. Once connected, the session
fills the same window at the window's current size.

Tab and Shift+Tab move between controls and select the text in each
field they reach. Click to place the cursor. Ctrl+A or a double click
selects the whole field. Shift with Left, Right, Home or End extends a
selection. Ctrl+V pastes the first line. Enter in a field connects.
On a button, Enter or Space activates it. Escape or **Quit** closes
the form.

The form only asks for the connection itself. Scaling, redirection and
other settings come from flags or the profile. Nothing typed into the
form is saved.

You can leave the password empty to sign in on the remote screen, if
the server allows it. Most servers require Network Level Authentication
and refuse an empty password, and each refusal may count as a failed
sign-in. The form never connects until you submit it.

The form is drawn by the viewer itself, so screen readers cannot read
it. With `-display` for several monitors, give the host and password as
flags or in the profile as before.

## Lost and ended connections

When the remote computer stops answering, the picture turns grey under
the notice **The remote computer is not responding…**, two seconds
after something the viewer sent went unanswered. Keys and clicks still
go to the session and arrive once it answers, and the colours return
with the answer. With several monitors every window shows it. If the
computer stays silent, the client gives the connection up after the
[heartbeat's timeout](cli.md#session) and the dialog takes over. The
notice appears on Linux only, and it shares
[the heartbeat's blind spots](library.md#defaults).

When the connection drops or the session ends, the viewer keeps the
session's last picture, dimmed, and shows a dialog over it. Keys and
clicks go to the dialog, not to the remote desktop, and the keyboard
grab is released. With several monitors the primary window has the
dialog, or another one if you closed it, and the others only dim. Click
that window before you use the keyboard.

While the client reconnects, the dialog shows the attempt, the attempt
limit, a countdown to the next attempt and the error that led to it.
Click **Cancel** to stop reconnecting. To cancel with the keyboard, press
Tab to focus Cancel, then Enter or Space. Enter, Space and Escape do
nothing until then, so that typing meant for the remote desktop cannot
stop the reconnect. A reconnect that resizes the desktop shows the
dialog only if it takes longer than a second.

When the session ends, the dialog is titled **Disconnected**. It says
why in plain words, with the error below, such as
`ERRINFO_LOGOFF_BY_USER` after a sign-out in the remote session. The
window stays open until you click **OK** or press Enter, Space or
Escape. The dialog ignores keys for its first half second, so a key
typed just as it appears does not close it unread. Closing the dialog
closes the viewer with all its windows.

Click **Retry** to connect again in the same windows, after the
connection was lost for good or you clicked Cancel. With the keyboard,
press Tab, then Enter or Space. The new session takes the windows'
current sizes. **Cancel** stops the attempt. If it fails, the dialog is
titled **Could not connect**, shows the error and offers Retry again.
There is no Retry after a session that the server ended, such as by a
sign-out, or after a refused password, since trying it again could lock
the account.

## Size and scaling

`-gui 1920x1080` requests a logical window size. In single-window mode
a device pixel ratio of 2 requests a 3840 × 2160 remote surface for that
window. Use `-no-dpr` to keep a one-to-one relationship between logical
window dimensions and the requested remote size.

The server can choose another size during startup. The viewer uses
the current framebuffer size when available. If the connection drops
before the viewer opens, it uses the requested size until a new
framebuffer arrives. **Retry** keeps the saved connection settings
and requests the current window size.

`-desktop-scale` changes the DPI request sent to the server. It affects
remote UI scaling independently of the local pixel ratio. The default
image filter is nearest-neighbor. Try `-interpolate` if scaled edges
look too sharp.

## H.264

The viewer offers H.264 to the server when it finds
[OpenH264](https://github.com/cisco/openh264) 2.x on 64-bit Linux or macOS.
Install your system's package, such as `openh264` on Arch Linux. At startup
the viewer decodes a short built-in clip and uses the library only if the
colours are right. The log (`-log`) names the decoder or says why H.264 is
off. Without one the server uses its other codecs.

Decoding runs on the processor, which can fall behind at 4K. Servers that
send AVC444 lose some colour detail, visible on small coloured text. Use
`-no-avc` in either case. It also keeps data from the server away from the
OpenH264 library.

## Multiple windows

`-display N[,P]` starts one window per monitor. Choose 1 to 16 monitors
and a zero-based primary index `P` less than `N` (default 0). The client
arranges the monitors left to right and shifts the primary to the
origin. For multiple monitors, the combined width and height must each
be 200 to 32,766 pixels. Each monitor can have sides of 200 to 8192
pixels and an even width: smaller sizes are raised, and an odd width loses
one pixel. A broker shares the remote session with the
viewer processes.

## Session shortcuts

| Shortcut | Action |
| --- | --- |
| Right Ctrl+F4 | Disconnect the session. In a multi-monitor session this closes all viewer windows. It also closes the dialog about a lost or ended connection. |
| F11 | Toggle fullscreen for the focused window. Leaving fullscreen gives the window back the size it had before. The resolution follows the size the window gets. |
| Ctrl+V | Share changed text and, in a single window, images. [File pastes](device-redirection.md#send-selected-files) require approval. |
| Ctrl+Shift+R | Redraw the single viewer window from its local framebuffer. |
| Ctrl+Shift+D | Save diagnostic images in the current working directory in single-window mode. |

Use the **right** Ctrl key and no other modifier to disconnect. Left
Ctrl+F4, plain F4 and F12 go to the remote desktop when the viewer
receives them. To disconnect with the mouse, close the viewer window
or the last remaining monitor window. Check the
[CLI status messages](cli.md#logging) to see how the session ended.

With clipboard sharing enabled, a window also offers a changed copy
when it gains focus, so you can paste from a remote menu. A single
window offers text and an image from the same copy together. For text
and images, Ctrl+V waits up to 250 ms for a pending reply before
forwarding V. The remote desktop can still
[paste an older copy](troubleshooting.md#connecting-and-displaying-a-session).

In scancode mode the viewer also sends the key left of Z on ISO
keyboards, which types `<` and `>` on many European layouts, and Pause,
which goes as Break with Ctrl held, as a keyboard sends it.
The extra keys of Brazilian and Japanese keyboards do not reach it:
Ebitengine reports no key for them. The browser viewer sends them.

The viewer gives the session the local Caps Lock and Num Lock states
when it connects or reconnects, and when its window regains the focus
after they changed while another window had it, so the numpad types
digits when Num Lock is on. Ebitengine does not report Scroll Lock: the session gets it
as off.

The diagnostic shortcuts also send their keys to the remote in scancode
mode. **Ctrl+Shift+D can save sensitive screen content.** It writes
`framebuf_*.ppm`, `screen_*.ppm` and any available `surface_*.ppm`
files. Repeating it can overwrite images with the same names.

## Input and audio

Use `-keyboard unicode` when the local layout should determine typed
characters. While Ctrl, Left Alt or the Windows key is held, keys go to
the session as keys instead, so shortcuts such as Ctrl+C, Ctrl+Z and
Alt+F work. Right Alt is AltGr on many layouts, which types characters
such as `@` and `€`, so keys pressed with it stay characters: use Left
Alt for Alt shortcuts. Right Alt itself goes to the session only with a
key that types no character, such as an arrow key, with a mouse button,
or when tapped alone. Sideways scrolling and the mouse's back and
forward buttons go to the session when its server supports them. Use `-audio-out` for playback. The CLI rejects `-audio-in`
with `-gui`. Use the [web viewer](web-viewer.md) for a microphone or camera.

On Linux, the viewer grabs the keyboard while one of its windows has the
focus and the session is connected. The desktop's shortcuts, such as the
Windows key opening KDE Plasma's application launcher, or Alt+Tab, then
go to the remote desktop. Click another window to use them locally
again. Use `-grab-keyboard=false`, or `grab-keyboard false` in a
profile, to leave them to the local desktop. For example, this lets
KWin use F12 for a drop-down terminal. If the desktop also handles
Ctrl+F4, use the window controls to disconnect. KWin passes shortcuts
through for an X11 window that grabs the keyboard. Other Linux desktops
have not been tested. The viewer does not grab the keyboard on Windows
or macOS.

The viewer's windows have the X11 window class `gopher-rdp`. With the
grab off, KDE Plasma can still leave its global shortcuts to the viewer:
add a rule in System Settings → Window Management → Window Rules that
matches the window class `gopher-rdp` and sets **Ignore global
shortcuts** to **Force** and **Yes**.

## Resources

- [Desktop implementation](../display/gui/)
- [Ebitengine installation and platform notes](https://ebitengine.org/en/documents/install.html)
