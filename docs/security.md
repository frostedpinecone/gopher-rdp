# Connection precautions

Use the client only with a server and network you trust. This guide
describes the behavior of this fork. For private reports see
[SECURITY.md](../SECURITY.md).

## Server identity

The default TLS configuration skips certificate chain and hostname
verification. An encrypted connection by itself does not establish
the identity of the remote server. The CLI negotiates security with the
server and by default falls back to older modes: from NLA to TLS alone,
where the password goes to a server whose certificate nobody checked,
and from there to Standard RDP Security.

Three switches tighten that, on the command line or as a line in a profile.
They apply to every connection of the run, including the connection
form, Retry and automatic reconnects.

| Switch | What it does |
| --- | --- |
| `-require-nla` | Refuses a server that does not select NLA. The password is sent only through CredSSP, and a failed sign-in is not tried again with TLS alone. |
| `-require-tls` | Refuses a server that selects Standard RDP Security. NLA stays optional, so the password can still go to an unchecked certificate. |
| `-single-auth-attempt` | Stops TLS/CredSSP version probes, TLS fallback and automatic reconnects once NLA has sent credentials, so a server that drops the socket instead of returning an error code cannot trigger repeated failed logons and lock out an account. |

A run that meets such a server stops with an error such as
`server did not select NLA` or `TLS is required` and does not go on in
the weaker mode. Use `-require-nla` with every server that offers NLA.
xrdp 0.10.1 offers none; see the [tested servers](compatibility.md).

The CLI has no flag for verifying certificates. If your environment
requires verified server identity, do not use the CLI for that session.
Embedders should decide their policy before calling `Connect`. The
[Go options](../options.go) include these controls.

| Library setting | What it does |
| --- | --- |
| `RequireNLA` | Refuses connections that cannot negotiate NLA through CredSSP, and leaves the password and automatic logon out of the Client Info PDU that follows it |
| `RequireTLS` | Refuses servers that offer only Standard RDP Security, the old mode without TLS, and leaves NLA optional. Nothing follows the connection request, and automatic retries stop. |
| `VerifyPeerCertificate` | Calls your verifier with the raw DER certificates on every TLS connection. Returning an error stops version probes, TLS fallback and automatic retries. Setting it turns `RequireTLS` on, since the old mode has no certificate to check. The default is nil. |
| `SingleAuthAttempt` | Stops retries if NLA fails after sending credentials. A network failure before sending them or a later drop of an established session can still trigger recovery. |

An explicit credential rejection stops retries regardless of
`SingleAuthAttempt`. See [when recovery stops](library.md#when-recovery-stops)
for the errors delivered to the application.

Standard RDP Security encrypts the password with a key that the server
sends unverified, so whoever answers in the server's place can read it.
Without `RequireTLS`, `RequireNLA` or a verifier, a server can choose that
mode or refuse the others until the client asks for it. `RequireTLS` alone
accepts any certificate.

Someone on the way can also remove NLA from the client's first request,
which nothing protects. The server repeats the request it received once TLS
is on. When that differs, the client ends the connection with
`ErrSecurityRequestChanged` and does not try again by itself. Without NLA it
has not sent the password by then. Do not rely on this alone: someone who
refuses the first request, or answers in the server's place, is not noticed.
`RequireNLA` refuses a connection without NLA in either case.

Requiring NLA alone does not validate the certificate. Applications that
require both should require NLA and validate the certificate against their
trusted roots and intended hostname. See the [TLS connection code](../connect.go)
and [Go certificate verification documentation](https://pkg.go.dev/crypto/x509#Certificate.Verify).

## Credentials and logs

- Use an explicit [private profile](configuration.md#private-session-file)
  with access limited to your account. The file is plaintext. The sample
  `gopher-rdp.conf` is tracked in Git.
- Avoid putting a password on a command line. Arguments can be recorded
  in shell history or appear in process listings.
- Check which profile is selected, especially when starting the program
  from an unfamiliar directory.
- Treat logs, crash reports, profiles, screenshots and clipboard data as
  private. Review diagnostics locally before sharing an excerpt.

## Browser access

The CLI binds its viewer to `127.0.0.1` and prints a fresh URL containing
a session token. Keep the whole URL private. Do not copy it into bug
reports, screen recordings or shared terminals. Stop the process after use.

The CLI also attempts to start a separate Go profiling listener on
`localhost:6060`. The viewer token does not protect that listener. It
answers only requests addressed to `localhost`, `127.0.0.1` or `::1`, so
a web page cannot reach it through DNS rebinding, and it does not serve
the command line, which holds a password given with `-pass`. Other users
and processes on the same machine can still reach it; consider them
before running the client on a shared host.

## Local resources

Clipboard redirection is enabled by default. Use `-no-clipboard` to opt
out. In the single desktop window, check the destination and every
file name before choosing **Share** or **Share and paste**. The
remote computer can read
[the selected files](device-redirection.md#send-selected-files) immediately.
Closing the connection ends access through the offer. Copies already
made on the remote computer remain there.

Start with read-only directory shares and add only the devices you
intend to make available to the remote computer. Check the entire profile
for repeated device entries. See [device redirection](device-redirection.md)
for the difference between browser capture and raw device access.

## Resources

- [Go TLS configuration](https://pkg.go.dev/crypto/tls#Config)
- [Command Line Interface Guidelines](https://clig.dev/)
- [Browser session middleware](../display/web/security.go)
