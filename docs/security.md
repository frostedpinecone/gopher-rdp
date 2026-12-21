# Connection precautions

Use the client only with a server and network you trust. This guide
describes the behavior of this fork. For private reports see
[SECURITY.md](../SECURITY.md).

## Server identity

The default TLS configuration skips certificate chain and hostname
verification. An encrypted connection by itself does not establish
the identity of the remote server. The CLI negotiates security with the
server and can fall back to older modes. It does not expose a flag for
requiring NLA or verifying certificates.

If your environment requires verified server identity, do not use the CLI
for that session. Embedders should decide their policy before calling
`Connect`. The [Go options](../options.go) include three independent controls.

| Library setting | What it does |
| --- | --- |
| `RequireNLA` | Refuses connections that cannot negotiate NLA through CredSSP, and leaves the password and automatic logon out of the Client Info PDU that follows it |
| `VerifyPeerCertificate` | Calls your verifier with the raw DER certificates on every TLS connection. Returning an error stops version probes, TLS fallback and automatic retries. The default is nil. |
| `SingleAuthAttempt` | Stops retries if NLA fails after sending credentials. A network failure before sending them or a later drop of an established session can still trigger recovery. |

An explicit credential rejection stops retries regardless of
`SingleAuthAttempt`. See [when recovery stops](library.md#when-recovery-stops)
for the errors delivered to the application.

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
out. Start with read-only directory shares and add only the devices you
intend to make available to the remote computer. Check the entire profile
for repeated device entries. See [device redirection](device-redirection.md)
for the difference between browser capture and raw device access.

## Resources

- [Go TLS configuration](https://pkg.go.dev/crypto/tls#Config)
- [Command Line Interface Guidelines](https://clig.dev/)
- [Browser session middleware](../display/web/security.go)
