# Web viewer

The Go process runs on your computer. It connects to the RDP server and
serves an embedded page on loopback. The browser handles drawing, keyboard,
mouse and optional media input. There is no separate web build step.

## Open a session

1. Follow the [quick start](../README.md#quick-start). Leave the terminal open.
2. Open the full URL printed by the current process on that computer.
   The URL includes a private token and changes on each launch.
3. The page sends its display size to the viewer. While **Connecting**
   is visible, the page discards typing and clicks. Wait for the remote
   desktop or sign-in screen. If the page stays blank, check the
   [diagnostic table](troubleshooting.md#connecting-and-displaying-a-session).
4. Sign out within the remote OS if you want to end the remote login.
   Use Ctrl+C to stop the local process.

With a single display, [RDP starts](architecture.md#from-startup-to-a-desktop)
before the browser finishes connecting. If you close the tab during
setup or the WebSocket connection fails to open, the session can keep
running. Use Ctrl+C in the terminal to stop it.

Once connected, closing the active tab ends the session, even during
automatic reconnection. Opening the same address in a second tab takes
over the session with the picture the viewer already has.

## Lost and ended connections

When the remote computer stops answering, the picture turns grey under
the notice **The remote computer is not responding…**, two seconds
after something the viewer sent went unanswered. Keys and clicks still
go to the session and arrive once it answers, and the colours return
with the answer. If it stays silent, the client gives the connection up
after the [heartbeat's timeout](cli.md#session) and the dialog below
takes over. The notice needs the viewer's program to run on Linux, and
it shares [the heartbeat's blind spots](library.md#defaults).

If the network drops the RDP connection, the open tabs keep the
session's last picture, dimmed, and show a **Reconnecting** dialog like
the [desktop viewer's](gui-viewer.md#lost-and-ended-connections) while
the client retries, as the [CLI's recovery settings](cli.md#session)
allow. It shows the attempt, the attempt limit, a countdown and the
error that led to the attempt. Once the client is back, the tabs redraw
the desktop. A reconnect that resizes the desktop shows the dialog only
if it takes longer than a second.

Click **Cancel** to stop reconnecting, which ends the session for every
tab. To cancel with the keyboard, press Tab to focus Cancel, then Enter
or Space. The page discards new keys, clicks, wheel movements and pastes
as soon as it learns of a connection loss, even before the dialog appears.
F5 cannot reload the page and the mouse's side buttons cannot navigate
away from the dialog. After recovery the page restores only keys and
buttons held since before the loss. Release a key or button first
pressed during the outage and press it again to use it.

When the session ends, the dialog is titled **Disconnected** and says
why, with the error below, such as `ERRINFO_LOGOFF_BY_USER` after a
sign-out in the remote session. The last picture stays visible behind it
until you close the tab. If a connection cannot be made, the dialog is
titled **Could not connect** and shows the error. The terminal prints
each attempt and the final reason too.

Click **Retry** to connect again on the same page, after the last
attempt failed, the connection could not be made or you clicked Cancel.
The viewer keeps running until then, with your password in memory. To
stop it, close the page showing **Retry** or press Ctrl+C in the terminal.
With several displays, close the landing page.
`-exit-on-disconnect` makes it stop by itself, for use in a script. A
session that the server ended, such as by a sign-out, offers no Retry and
stops the viewer. So does a refused password, since trying it again could
lock the account.

## Multiple displays

Launch a [multi-display profile](../RUN_EXAMPLES.md#browser). The initial
page lists monitors. Open a tab for each display and move the tabs to the
desired screens. They share one RDP session. Resize the windows to adjust
the display layout.

**Keep the landing page open.** Closing its control connection ends the
shared session, also during a retry. Click its **Disconnect** button when
finished. A reconnect keeps the display layout the tabs set.

Multi-display web sessions do not wire webcam capture (`-camera`) or forward
`-no-dpr` and `-interpolate` to monitor tabs. Use a single display when you
need those options.

## Display and input

- In a single display, the browser uses the viewport and device pixel
  ratio. `-no-dpr` requests logical pixels. `-interpolate` selects
  bilinear filtering. The renderer tries WebGL and falls back to Canvas 2D.
- The page asks for H.264 only after decoding a small test picture. If that
  takes longer than a moment, the session starts without H.264 and turns it
  on when the picture is there.
  `-no-avc` turns off H.264 pass-through. This can help distinguish
  browser decoding problems from broader connection failures.
- `-keyboard scancode` sends physical keys, including the key left of Z
  on ISO keyboards, the extra Brazilian and Japanese keys and Pause,
  which goes as Break with Ctrl held. If the local and remote layouts
  differ, try `-keyboard unicode` for typed text. In Unicode mode the
  page also sends emoji, characters composed with dead keys, text from
  input methods such as those for Chinese and Japanese, and text from
  mobile keyboards; a hidden text field holds the focus for them. Right
  Alt, which is AltGr on many layouts, goes to the session only with a
  key that types no character, with a mouse button, or tapped alone.
- Sideways scrolling and the mouse's Back and Forward buttons go to the
  session when its server supports them. You can hold more than one
  button and release them in either order. In Chromium, the page also
  prevents those clicks from navigating the browser's history.
  WebKitGTK 2.54.6, with GTK 3 and with GTK 4, reports both side
  buttons to a page as button 0 with no button held, so the page cannot
  tell them apart and sends neither. A program that shows the page in such a view has to
  send them itself with the library's [SendMouseX](library.md#send-input).
  Firefox is unchecked.
- The page gives the session the local Caps Lock, Num Lock and Scroll
  Lock states with the first key press, click or pointer move after it
  connects or reconnects, and after the tab regains the focus when they
  changed meanwhile.
- The browser keeps F11 for fullscreen. The page forwards F12 if the
  browser delivers it. The [desktop viewer's disconnect shortcut](gui-viewer.md#session-shortcuts)
  applies only to native windows.
- Ctrl+V pastes plain text. On macOS, the page translates Cmd+C and
  Cmd+V to Ctrl+C and Ctrl+V. A remote copy reaches the browser as
  text. Images copied in the session stay there.
- To preserve formatting within the remote desktop, the page skips
  sending text identical to the last shared copy. After **Retry** it can
  still remember text that the new session lacks. For a new offer, the
  viewer waits up to 250 ms for a reply, then forwards the paste key
  even on timeout. Check the [pasted text](troubleshooting.md#connecting-and-displaying-a-session)
  before using it.
- When the tab loses focus, it releases the keys and mouse buttons it
  held in the session. A drag continues outside the canvas. If the
  browser cancels the drag or takes pointer capture away from the
  canvas, the page releases the remaining buttons.
- Clipboard access depends on browser permissions and user interaction.
  The example session profile disables clipboard sharing. Remove that
  setting only when you want to share clipboard contents.

## Media

Use [audio and camera options](device-redirection.md#browser-media) to
choose what the remote session can receive. The browser may require a
click before playing sound. A browser that can display the desktop
may still lack an H.264 encoder for camera capture.

The page stops the microphone and camera when the session loses its
connection or the viewer socket closes. It also releases a device
when capture ends or setup fails. A browser permission prompt may
remain open after capture stops. Granting it later releases the
stream immediately, even if a new request has started.

## Resources

- [Browser client source](../display/web/index.html)
- [MDN Clipboard API](https://developer.mozilla.org/en-US/docs/Web/API/Clipboard_API)
- [MDN media capture permissions](https://developer.mozilla.org/en-US/docs/Web/API/MediaDevices/getUserMedia)
