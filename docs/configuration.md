# Session configuration

A session file holds the settings for one connection. Keep the target and
account in the file and choose a viewer at launch. This lets you switch
between the [browser](web-viewer.md) and [desktop](gui-viewer.md) without
maintaining two copies of a password.

## Private session file

The [quick start](../README.md#quick-start) uses
`~/.config/gopher-rdp/session.conf`. This is a suggested location selected
with `-config`. The client does not search that directory automatically.

On Linux or macOS, create the private directory and file from any directory.
This preserves an existing file and limits access to the current user.

```bash
mkdir -p "$HOME/.config/gopher-rdp" && \
chmod 700 "$HOME/.config/gopher-rdp" && \
touch "$HOME/.config/gopher-rdp/session.conf" && \
chmod 600 "$HOME/.config/gopher-rdp/session.conf"
```

On Windows, keep the file in a directory accessible only to your account,
such as `$HOME\.config\gopher-rdp\session.conf`, which the
[run commands](../REQUIREMENTS.md#build-and-run) use.

Open the file in a local editor. Replace the example hostname and username.
Leave out the domain if your account has none.

```text
host desktop.example.org
user alex
domain EXAMPLE
no-clipboard true
```

If the server requires Network Level Authentication (NLA), add the `pass`
key followed by a space and your password **in that private file**.
The value is plaintext. Alternatively, leave it out and type it into the
desktop viewer's [connection form](gui-viewer.md#connection-form). Check the
[server identity limitations](security.md#server-identity) first. Never put
sign-in details in the tracked [sample](../gopher-rdp.conf).

## File selection and overrides

The CLI reads one file, selecting the first match in this order.

1. An explicit `-config file` or `-config=file`. An unreadable file stops startup.
2. `gopher-rdp.conf` beside the executable.
3. `gopher-rdp.conf` in the working directory.

Without a file you can still supply options on the command line.
The parser prepends file options to command-line arguments. Later scalar
flags such as `-port` win. Repeatable `drive`, `printer`, `serial`, `parallel`
and `usb` entries accumulate. Review the entire file before sharing devices.

## Syntax

- Use one [CLI option](cli.md) per line, without the leading dash. Separate
  the key and value with spaces or tabs. The remaining text is the value.
- Blank lines and lines beginning with `#` are ignored. A space or tab
  followed by `#` starts a trailing comment, even inside a password.
- Values are literal. Shell quotes, `~` and environment variables are not
  expanded. Use absolute paths for devices and directories.
- For visual settings, `auto-reconnect` and `grab-keyboard`, write `true`
  or `false`.
  A bare switch enables it. For `camera`, `admin`, `no-clipboard`, `no-gfx`,
  `no-avc`, `exit-on-disconnect`, `require-nla`, `require-tls` and
  `single-auth-attempt`, `false` omits that occurrence. Removing an earlier
  entry is the clearest way to turn it off.
- For optional arguments such as `web`, `gui` and `audio-out`, omit the
  entire line to disable them. Use `-no-dpr` and `-interpolate` on the CLI.

For example, add these lines to a profile dedicated to two browser displays.
The second display is primary. Launch this profile without a GUI flag.

```text
web 8080
display 2,1
keyboard scancode
auto-reconnect true
reconnect-attempts 3
```

## Resources

- [Configuration and flag parser](../client/main.go)
- [Session examples](../RUN_EXAMPLES.md)
- [Command Line Interface Guidelines on handling secrets](https://clig.dev/)
