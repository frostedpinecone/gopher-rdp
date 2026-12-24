package main

// usageText is the -help text after its version line.
const usageText = `Usage: gopher-rdp [options]

General:
  -version                 Show version and exit
  -help, -usage            Show this help message
  -config file             Load options from a non-empty profile path
                           Default: gopher-rdp.conf beside executable or in current directory

Connection:
  -host string             RDP server hostname or IP (optional with single-window -gui)
  -port int                Decimal RDP port, 1 to 65535 (default 3389)
                           With no host, the form keeps this port for a bare name.
                           A port typed in the form overrides it.
  -user string             Username (defaults to local OS user)
  -pass string             Password (omit for Windows login screen)
  -domain string           Windows domain
  -cookie string           Routing cookie
  -require-nla             Refuse a server that does not select NLA, so that the
                           password is sent only through CredSSP
  -require-tls             Refuse Standard RDP Security, the mode without TLS;
                           NLA stays optional and any certificate is accepted
  -single-auth-attempt     Stop version probes, TLS fallback and automatic reconnects
                           if NLA fails after sending credentials

Display:
  -display N[,P]           Use 1 to 16 displays with -web or -gui
                           P is the zero-based primary index (default 0)
                           Browser tabs report their own sizes
                           Example: -display 3,1 (3 displays, second is primary)
  -depth int               Color depth: 8, 15, 16, 24, 32 (default 32)
  -desktop-scale int       DPI zoom percent, 100-500 (default 0 = off)
  -device-scale int        Physical DPI tier: 100=standard, 140=high, 180=very high
                           (used with -desktop-scale for server-side UI scaling)
  -no-dpr                  Use logical dimensions in single-display viewers (skip DPR scaling)
  -interpolate             Use bilinear interpolation instead of nearest-neighbor (all viewers)
  -grab-keyboard=false     Leave desktop shortcuts such as Meta and Alt+Tab to the local desktop
                           (desktop viewer on Linux; by default they go to the remote while it has focus)
  -no-gfx                  Disable RDPGFX graphics pipeline (EGFX)
  -no-avc                  Disable H.264/AVC codec (force RemoteFX/ClearCodec)
  -keyboard string         Keyboard input mode: scancode or unicode (default scancode)
                           scancode = physical keys (remote layout determines chars)
                           unicode  = typed characters (local layout determines chars)
  -gui [WxH]               Graphical desktop viewer (default 1600x900)
  -web [port]              Web viewer (default port 8080)

Session:
  -admin                   Connect to the console (admin) session
  -heartbeat int           Heartbeat timeout in seconds, 0 to disable (default 10)
  -auto-reconnect          Enable automatic reconnection (default true)
  -reconnect-attempts int  Attempts per lost connection, 0 = unlimited (default 10)
  -exit-on-disconnect      Stop the web viewer when its session is lost, without Retry

Visuals (all enabled by default; use -flag=false to disable):
  -wallpaper               Desktop wallpaper
  -window-drag             Show window contents while dragging
  -menu-animations         Menu animations
  -theming                 Visual themes (Aero/Luna)
  -cursor-shadow           Cursor shadow
  -cursor-settings         Cursor blink settings
  -font-smoothing          ClearType font smoothing
  -desktop-composition     Desktop composition / Aero Glass
  -disable-visuals         Disable all visual effects

Redirect (clipboard on by default):
  -no-clipboard            Disable clipboard redirection
  -audio-out [opts]        Audio output (omit = no audio at all)
                           opts: remote, or stereo,mono,hirate,lorate,Nms,pcm,Hz
  -audio-in [opts]         Audio input (default mono,lorate,5ms, -web only)
                           opts: stereo,mono,hirate,lorate,Nms,pcm,Hz
  Audio examples:
                                     (omit -audio-out = no audio at all)
    -audio-out                       redirect to client: stereo, 44100+ Hz, 15ms
    -audio-out remote                play audio on server (no redirection)
    -audio-out mono,lorate,30ms      redirect: mono, any sample rate, 30ms buffer
    -audio-out pcm,48000             redirect: PCM only (no ADPCM), at least 48000 Hz
    -audio-in                        defaults: mono, any rate, 5ms buffer
    -audio-in stereo,hirate,10ms     stereo, 44100+ Hz, 10ms buffer
    -audio-out -audio-in             output + microphone together

  -drive d:/home/user/dir   Share local directory as drive D: (repeatable)
  -drive d:/tmp:ro         Share as read-only
  -drive d:C:\Users\me     On Windows, share a local Windows directory
  -serial name:/dev/path   Redirect serial port (repeatable)
                           Example: -serial COM3:/dev/ttyUSB0
  -parallel name:/dev/path Redirect parallel port (repeatable)
                           Example: -parallel LPT1:/dev/lp0
  -printer name:/output/dir  Redirect printer, save jobs to directory (repeatable)
                           Optional: :driver=X (default MS Publisher Imagesetter)
                           Optional: :ipp=URL (submit jobs via IPP)
                           Optional: :default (announce as default printer)
                           IPP-only: -printer MyPrn:ipp=http://127.0.0.1:631/printers/hp
                           Both:     -printer MyPrn:/tmp/print:ipp=http://127.0.0.1:631/printers/hp
                           Example:  -printer MyPrn:/tmp/print:driver=HP LaserJet:default
  -smartcard [socket]      Enable smartcard redirection via pcsclite
                           Default socket: /var/run/pcscd/pcscd.comm
  -usb auto                Select eligible USB devices automatically (also -usb '*')
  -usb vid:pid             Redirect USB device by vendor:product ID (hex, repeatable)
                           One zero ID matches any ID in that position on Linux.
                           Example: -usb 1234:5678
  -usb bus,addr            Redirect USB device by bus number and address (decimal)
                           Example: -usb 1,5 (bus 1, device address 5)
                           Both numeric formats reject all-zero pairs.
  -camera                  Enable webcam redirection via RDPECAM (web viewer only)

Logging (disabled by default):
  -log [COMP,COMP,...]     Enable logging (default: all components, info, stderr)
  -log-level string        Minimum level (default "info"):
                             all/trace  per-tile/pixel dumps, codec coefficients
                             debug      protocol detail: PDU types, codec headers, sizes
                             info       connection lifecycle milestones
                             warn       unexpected but recoverable issues
                             error      failures affecting the session
  -log-file [name.log]     Write logs to file (default gopher-rdp.log)

  Components: RDP, TPKT, NLA, X224, MCS, SEC, LIC, PDU, FASTPATH, POINTER,
    EGFX, CLEARCODEC, DVC, DISP, CLIPRDR, RDPSND, AUDIN, RDPDR, URBDRC, RDPECAM, BITMAP, GUI, WEB

  Examples:
    -log                          all components, info level, stderr
    -log -log-level debug         all components, debug level
    -log NLA -log-level debug     NLA/CredSSP auth only, debug level
    -log MCS,PDU                  MCS + PDU, info level
    -log -log-file                all to gopher-rdp.log
    -log -log-file session.log    all to custom file

Profiling:
  -cpu-profile file        Write CPU profile to file
  -mem-profile file        Write heap profile to file on exit
                           pprof server always on http://localhost:6060
  -stats interval          Print received bytes and frame times to stderr at this
                           interval (e.g. 10s, at least 1s) and in total at the end

Config file format:
  key value per line (space/tab separated), keys = flag names without -
  # comments (full-line or inline after whitespace), blank lines ignored
  Repeatable keys (drive, serial, parallel, printer, usb) accumulate from config + CLI
  Boolean keys: "key true" or bare "key" = enabled, "key false" = disabled
  This includes no-dpr and interpolate. The last setting wins.
  CLI flags override config values for scalar options
  Use -flag=false on the CLI. Positional arguments are rejected.

  Example (gopher-rdp.conf):
    host 10.0.0.1
    user admin
    depth 32
    gui 1920x1080
    wallpaper false
    desktop-composition false
    drive share:/home/user/dir
    drive tmp:/tmp:ro
    log RDPDR,EGFX
`
