// gopher-rdp is a pure Go RDP client.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"time"

	rdp "github.com/frostedpinecone/gopher-rdp"
	"github.com/frostedpinecone/gopher-rdp/display/web"
	"github.com/frostedpinecone/gopher-rdp/protocol/disp"
)

// version reports the CLI release version for -version and -help output.
const version = "1.0.3-dev"

// optionalString implements [flag.Value] as a boolean-style flag that
// also accepts an optional string value. Passing -log-file sets it to
// the default "gopher-rdp.log"; passing -log-file=name.log sets it to
// "name.log".
type optionalString struct {
	val string
	set bool
}

// IsBoolFlag lets the flag appear without a value.
func (o *optionalString) IsBoolFlag() bool { return true }

// String returns the value.
func (o *optionalString) String() string { return o.val }

// Set records that the flag appeared, with its value.
func (o *optionalString) Set(s string) error {
	o.set = true
	o.val = s
	return nil
}

// audioFlag implements [flag.Value] as a boolean-style flag that also
// accepts comma-separated suboptions. Passing -audio-out sets defaults;
// passing -audio-out=stereo,hirate,15ms parses tokens.
//
// Tokens: stereo/mono, hirate/lorate, Nms, pcm, all-digits = exact Hz.
type audioFlag struct {
	cfg    rdp.AudioConfig
	set    bool
	remote bool // "remote" token: audio plays on server
}

// IsBoolFlag lets the flag appear without options.
func (a *audioFlag) IsBoolFlag() bool { return true }

// String returns no default for the help text.
func (a *audioFlag) String() string { return "" }

// Set applies the comma-separated options.
func (a *audioFlag) Set(s string) error {
	a.set = true
	if s == "true" {
		return nil // keep defaults
	}
	if s == "remote" {
		a.remote = true
		return nil
	}
	for tok := range strings.SplitSeq(s, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		switch {
		case tok == "stereo":
			a.cfg.Stereo = true
		case tok == "mono":
			a.cfg.Stereo = false
		case tok == "hirate":
			a.cfg.MinRate = 44100
		case tok == "lorate":
			a.cfg.MinRate = 0
		case tok == "pcm":
			a.cfg.PCMOnly = true
		case strings.HasSuffix(tok, "ms"):
			n, err := strconv.Atoi(tok[:len(tok)-2])
			if err != nil || n < 0 {
				return fmt.Errorf("invalid buffer size: %q", tok)
			}
			a.cfg.BufMs = n
		default:
			// All-digits: minimum sample rate in Hz
			n, err := strconv.ParseUint(tok, 10, 32)
			if err != nil {
				return fmt.Errorf("unknown audio option: %q", tok)
			}
			a.cfg.MinRate = uint32(n)
		}
	}
	return nil
}

// config returns the audio settings, or nil when the flag was not given
// or keeps audio on the server.
func (a *audioFlag) config() *rdp.AudioConfig {
	if !a.set || a.remote {
		return nil
	}
	c := a.cfg // copy
	return &c
}

// displayFlag parses -display N[,P] where P is the primary index.
type displayFlag struct {
	count   int
	primary int
	set     bool
}

// String returns no default for the help text.
func (d *displayFlag) String() string { return "" }

// Set reads N or N,P.
func (d *displayFlag) Set(s string) error {
	primary := 0
	// Parse "N,P" or "N"
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		p, err := strconv.Atoi(s[idx+1:])
		if err != nil || p < 0 {
			return fmt.Errorf("display primary index: %q", s[idx+1:])
		}
		primary = p
		s = s[:idx]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return fmt.Errorf("display format: N[,P] (e.g. 3 or 3,1)")
	}
	if n > rdp.MaxMonitors {
		return fmt.Errorf("display count %d exceeds the maximum of %d", n, rdp.MaxMonitors)
	}
	if primary >= n {
		return fmt.Errorf("primary index %d must be less than display count %d", primary, n)
	}
	*d = displayFlag{count: n, primary: primary, set: true}
	return nil
}

// positionMonitors auto-positions monitors left-to-right. Monitors with
// Width=0 (auto-detect) are skipped during positioning — they get positioned
// dynamically when their browser tab connects.
func positionMonitors(monitors []rdp.MonitorConfig) {
	xPos := 0
	for i := range monitors {
		monitors[i].X = xPos
		monitors[i].Y = 0
		xPos += monitors[i].Width // Width=0 for auto-detect → no advance
	}
}

// monitorBounds returns the bounding box of all monitors with known
// resolutions, or 1600x900 if no monitor has a known resolution.
func monitorBounds(monitors []rdp.MonitorConfig) (int, int) {
	var totalW, maxH int
	for _, m := range monitors {
		if r := m.X + m.Width; r > totalW {
			totalW = r
		}
		if b := m.Y + m.Height; b > maxH {
			maxH = b
		}
	}
	if totalW == 0 {
		totalW = 1600
	}
	if maxH == 0 {
		maxH = 900
	}
	return totalW, maxH
}

// driveFlag collects -drive flags.
// Format: "name:/local/path", "name:/local/path:ro",
// or on Windows: "name:X:\path", "name:X:\path:ro".
type driveFlag []rdp.DriveRedirect

// String returns no default for the help text.
func (d *driveFlag) String() string { return "" }

// Set splits at the first colon to preserve Windows drive letters.
func (d *driveFlag) Set(s string) error {
	name, path, _ := strings.Cut(s, ":")
	path, readOnly := strings.CutSuffix(path, ":ro")
	if name == "" || path == "" {
		return fmt.Errorf("drive format: name:/path or name:/path:ro")
	}

	dr := rdp.DriveRedirect{Name: name, LocalPath: path, ReadOnly: readOnly}
	*d = append(*d, dr)
	return nil
}

// serialFlag collects -serial flags. Format: "name:/dev/ttyUSB0"
type serialFlag []rdp.SerialRedirect

// String returns no default for the help text.
func (sf *serialFlag) String() string { return "" }

// Set adds one name:/dev/path port.
func (sf *serialFlag) Set(s string) error {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 || idx >= len(s)-1 {
		return fmt.Errorf("serial format: name:/dev/path (e.g. COM3:/dev/ttyUSB0)")
	}
	name := s[:idx]
	path := s[idx+1:]
	if path == "" {
		return fmt.Errorf("serial format: name:/dev/path")
	}
	*sf = append(*sf, rdp.SerialRedirect{Name: name, Path: path})
	return nil
}

// parallelFlag collects -parallel flags. Format: "name:/dev/lp0"
type parallelFlag []rdp.ParallelRedirect

// String returns no default for the help text.
func (pf *parallelFlag) String() string { return "" }

// Set adds one name:/dev/path port.
func (pf *parallelFlag) Set(s string) error {
	idx := strings.IndexByte(s, ':')
	if idx <= 0 || idx >= len(s)-1 {
		return fmt.Errorf("parallel format: name:/dev/path (e.g. LPT1:/dev/lp0)")
	}
	name := s[:idx]
	path := s[idx+1:]
	if path == "" {
		return fmt.Errorf("parallel format: name:/dev/path")
	}
	*pf = append(*pf, rdp.ParallelRedirect{Name: name, Path: path})
	return nil
}

// printerFlag collects -printer flags.
// Format: "name:/output/dir[:driver=X][:ipp=URL][:default]"
// or IPP-only: "name:ipp=URL[:driver=X][:default]"
type printerFlag []rdp.PrinterRedirect

// errPrinterFormat describes the -printer value.
var errPrinterFormat = errors.New("printer format: name:/output/dir[:driver=X][:ipp=URL][:default]")

// String returns no default for the help text.
func (pf *printerFlag) String() string { return "" }

// Set adds one printer. The IPP URL is cut out first, because URLs
// contain colons; options after it belong to it, and options after the
// output directory override them.
func (pf *printerFlag) Set(s string) error {
	name, rest, _ := strings.Cut(s, ":")
	if name == "" || rest == "" {
		return errPrinterFormat
	}
	pr := rdp.PrinterRedirect{Name: name}
	if url, ok := strings.CutPrefix(rest, "ipp="); ok {
		pr.IPPURL = cutIPPOptions(url, &pr)
	} else {
		dir, url, hasIPP := strings.Cut(rest, ":ipp=")
		if hasIPP {
			pr.IPPURL = cutIPPOptions(url, &pr)
		}
		pr.OutputDir = cutPrinterOptions(dir, &pr)
	}
	if pr.OutputDir == "" && pr.IPPURL == "" {
		return errPrinterFormat
	}
	*pf = append(*pf, pr)
	return nil
}

// cutIPPOptions removes trailing :default and :driver=X options from an
// IPP URL and records them in pr. A driver name cannot contain a colon,
// so the URL's own colons stay.
func cutIPPOptions(url string, pr *rdp.PrinterRedirect) string {
	for {
		if u, ok := strings.CutSuffix(url, ":default"); ok {
			pr.IsDefault = true
			url = u
		} else if i := strings.LastIndex(url, ":driver="); i >= 0 && !strings.Contains(url[i+8:], ":") {
			pr.DriverName = url[i+8:]
			url = url[:i]
		} else {
			return url
		}
	}
}

// cutPrinterOptions removes trailing :driver=X and :default options from
// an output directory and records them in pr.
func cutPrinterOptions(dir string, pr *rdp.PrinterRedirect) string {
	for {
		last := strings.LastIndexByte(dir, ':')
		if last < 0 {
			return dir
		}
		switch suffix := dir[last+1:]; {
		case strings.HasPrefix(suffix, "driver="):
			pr.DriverName = suffix[7:]
		case suffix == "default":
			pr.IsDefault = true
		default:
			return dir
		}
		dir = dir[:last]
	}
}

// usbFlag collects -usb flags. Format: "auto", "vid:pid" (hex), or
// "bus,addr" (decimal).
type usbFlag []rdp.USBRedirect

// String returns no default for the help text.
func (uf *usbFlag) String() string { return "" }

// Set adds one device, or every device for auto.
func (uf *usbFlag) Set(s string) error {
	// Auto mode: redirect all devices (HID and hubs excluded)
	if s == "auto" || s == "*" {
		*uf = append(*uf, rdp.USBRedirect{})
		return nil
	}
	selector, err := numericUSBSelector(s)
	if err != nil {
		return err
	}
	if selector == (rdp.USBRedirect{}) {
		return errors.New("usb selector values cannot both be zero (use auto for automatic selection)")
	}
	*uf = append(*uf, selector)
	return nil
}

// numericUSBSelector parses a hex vendor/product or decimal bus/address pair.
func numericUSBSelector(s string) (rdp.USBRedirect, error) {
	// Try vid:pid format first (hex values)
	if idx := strings.IndexByte(s, ':'); idx > 0 {
		vid, err := strconv.ParseUint(s[:idx], 16, 16)
		if err != nil {
			return rdp.USBRedirect{}, fmt.Errorf("usb vid:pid - invalid VID %q (use hex, e.g. 1234:5678)", s[:idx])
		}
		pid, err := strconv.ParseUint(s[idx+1:], 16, 16)
		if err != nil {
			return rdp.USBRedirect{}, fmt.Errorf("usb vid:pid - invalid PID %q (use hex, e.g. 1234:5678)", s[idx+1:])
		}
		return rdp.USBRedirect{VID: uint16(vid), PID: uint16(pid)}, nil
	}
	// Try bus,addr format (decimal values)
	if idx := strings.IndexByte(s, ','); idx > 0 {
		bus, err := strconv.ParseUint(s[:idx], 10, 8)
		if err != nil {
			return rdp.USBRedirect{}, fmt.Errorf("usb bus,addr - invalid bus %q (use decimal, e.g. 1,5)", s[:idx])
		}
		addr, err := strconv.ParseUint(s[idx+1:], 10, 8)
		if err != nil {
			return rdp.USBRedirect{}, fmt.Errorf("usb bus,addr - invalid addr %q (use decimal, e.g. 1,5)", s[idx+1:])
		}
		return rdp.USBRedirect{BusNum: uint8(bus), DevAddr: uint8(addr)}, nil
	}
	return rdp.USBRedirect{}, errors.New("usb format: auto, vid:pid (hex, e.g. 1234:5678), or bus,addr (decimal, e.g. 1,5)")
}

// FilterHandler implements [slog.Handler] with component filtering and
// custom "[GOPHER-RDP LEVEL] msg key=val" output format.
type FilterHandler struct {
	w          io.Writer
	components map[string]struct{} // nil = allow all
	level      slog.Level
	preAttrs   []slog.Attr // attrs added via WithAttrs
}

// NewFilterHandler creates a FilterHandler. If comps is "all" or empty, all
// components are allowed; otherwise only the comma-separated names pass.
func NewFilterHandler(w io.Writer, comps string, level slog.Level) *FilterHandler {
	var m map[string]struct{}
	comps = strings.ToUpper(strings.TrimSpace(comps))
	if comps != "" && comps != "ALL" {
		m = make(map[string]struct{})
		for c := range strings.SplitSeq(comps, ",") {
			c = strings.TrimSpace(c)
			if c != "" {
				m[c] = struct{}{}
			}
		}
	}
	return &FilterHandler{w: w, components: m, level: level}
}

// Enabled reports whether the level reaches the handler's minimum.
func (h *FilterHandler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.level
}

// levelName names a level in log lines, with TRACE below DEBUG.
func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "ERROR"
	case l >= slog.LevelWarn:
		return "WARN"
	case l >= slog.LevelInfo:
		return "INFO"
	case l >= slog.LevelDebug:
		return "DEBUG"
	default:
		return "TRACE"
	}
}

// Handle writes a record from an allowed component as one line.
func (h *FilterHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < h.level {
		return nil
	}

	// Collect all attrs (pre-attrs from WithAttrs + record attrs)
	allAttrs := make([]slog.Attr, 0, len(h.preAttrs)+r.NumAttrs())
	allAttrs = append(allAttrs, h.preAttrs...)
	r.Attrs(func(a slog.Attr) bool {
		allAttrs = append(allAttrs, a)
		return true
	})

	// Extract component, filter, and separate from other attrs.
	var comp string
	var extras []slog.Attr
	for _, a := range allAttrs {
		if a.Key == "component" {
			comp = a.Value.String()
		} else {
			extras = append(extras, a)
		}
	}
	if h.components != nil {
		if comp == "" {
			return nil
		}
		if _, ok := h.components[comp]; !ok {
			return nil
		}
	}

	// Format: 2006-01-02 15:04:05 [GOPHER-RDP COMP LEVEL] msg, key=val, key=val
	var b strings.Builder
	b.WriteString(r.Time.Format("2006-01-02 15:04:05"))
	b.WriteString(" [GOPHER-RDP ")
	if comp != "" {
		b.WriteString(comp)
		b.WriteByte(' ')
	}
	b.WriteString(levelName(r.Level))
	b.WriteString("] ")
	b.WriteString(r.Message)
	for _, a := range extras {
		b.WriteString(", ")
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(a.Value.String())
	}
	b.WriteByte('\n')
	_, err := io.WriteString(h.w, b.String())
	return err
}

// WithAttrs returns a handler that adds attrs to every record.
func (h *FilterHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	combined := make([]slog.Attr, len(h.preAttrs), len(h.preAttrs)+len(attrs))
	copy(combined, h.preAttrs)
	combined = append(combined, attrs...)
	return &FilterHandler{
		w:          h.w,
		components: h.components,
		level:      h.level,
		preAttrs:   combined,
	}
}

// WithGroup returns the handler unchanged: the client uses no groups.
func (h *FilterHandler) WithGroup(_ string) slog.Handler {
	return h
}

// parseLogLevel reads -log-level; an unknown name means info.
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "all", "trace":
		return rdp.LevelTrace
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default: // "info" or anything else
		return slog.LevelInfo
	}
}

// valueKind describes how a flag consumes an argument.
type valueKind uint8

const (
	requiredValue valueKind = iota // takes the next argument, even a flag-like value
	optionalValue                  // also works as a bare flag
	booleanValue                   // explicit values must use -name=value
)

// flagKinds lets profile expansion and the command-line scan follow the
// same registrations as the parser, without setting any live flags.
var flagKinds = func() map[string]valueKind {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	defineFlags(fs)
	kinds := make(map[string]valueKind)
	fs.VisitAll(func(f *flag.Flag) {
		switch v := f.Value.(type) {
		case *optionalString, *audioFlag:
			kinds[f.Name] = optionalValue
		case interface{ IsBoolFlag() bool }:
			if v.IsBoolFlag() {
				kinds[f.Name] = booleanValue
			}
		default:
			kinds[f.Name] = requiredValue
		}
	})
	return kinds
}()

// configSource is the config file a run read: its path as given and
// the identity of the file read, which no output may overwrite.
type configSource struct {
	path string
	info os.FileInfo
}

// parseConfigFile reads a config file and returns synthetic CLI args and
// the identity of the file it read.
// Format: key value per line, # comments, blank lines ignored.
func parseConfigFile(path string) ([]string, os.FileInfo, error) {
	// The path comes from the user's own -config flag, or is the default
	// file beside the executable or in the working directory.
	file, err := os.Open(path) //nolint:gosec // G703: reading the config file the user named is the point
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	var data []byte
	if err == nil {
		data, err = io.ReadAll(file)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, nil, err
	}
	var args []string
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := configLine(line)
		if !ok {
			continue
		}
		lineArgs, err := configArgs(key, value)
		if err != nil {
			return nil, nil, err
		}
		args = append(args, lineArgs...)
	}
	return args, info, nil
}

// configLine splits a config line into its key and value, after
// removing a comment that starts the line or follows a space or tab. It
// reports false for a line without a key.
func configLine(line string) (key, value string, ok bool) {
	if idx := strings.Index(line, " #"); idx >= 0 {
		line = line[:idx]
	}
	if idx := strings.Index(line, "\t#"); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' {
		return "", "", false
	}
	if idx := strings.IndexAny(line, " \t"); idx >= 0 {
		return line[:idx], strings.TrimSpace(line[idx+1:]), true
	}
	return line, "", true
}

// configArgs returns the command-line arguments for one config entry.
func configArgs(key, value string) ([]string, error) {
	kind := flagKinds[key]
	if kind == requiredValue {
		return []string{"-" + key, value}, nil
	}
	if value == "" {
		return []string{"-" + key}, nil
	}
	if kind == booleanValue {
		value = strings.ToLower(value)
		if value != "true" && value != "false" {
			return nil, fmt.Errorf("flag %q: expected true or false, got %q", key, value)
		}
	}
	return []string{"-" + key + "=" + value}, nil
}

// profilingAddr is where the profiling server listens.
const profilingAddr = "localhost:6060"

// cliFlags holds the parsed command line.
type cliFlags struct {
	host, user, pass, domain, cookie          string
	port                                      int
	requireNLA, requireTLS, singleAuthAttempt bool

	displays                  displayFlag
	depth                     int
	desktopScale, deviceScale int
	keyboard                  string
	noGfx, noAvc, noDPR       bool
	interpolate, grabKeyboard bool
	gui, web                  optionalString

	wallpaper, windowDrag, menuAnim, theming bool
	cursorShadow, cursorSettings, fontSmooth bool
	desktopComp, disableVisuals              bool

	noClipboard, camera bool
	audioOut, audioIn   audioFlag
	drives              driveFlag
	serials             serialFlag
	parallels           parallelFlag
	printers            printerFlag
	smartcard           optionalString
	usb                 usbFlag

	admin, autoReconnect, exitOnDisconnect bool
	heartbeat, reconnectAttempts           int

	log, logFile                     optionalString
	logLevel, cpuProfile, memProfile string
	stats                            time.Duration

	// logOut is the -log-file newLogger opened, nil without one. The
	// windows of the multi-monitor viewer log to it too.
	logOut *os.File
}

// defineFlags registers the command-line flags on fs.
func defineFlags(fs *flag.FlagSet) *cliFlags {
	f := &cliFlags{}
	f.defineConnection(fs)
	f.defineDisplay(fs)
	f.defineVisuals(fs)
	f.defineRedirects(fs)
	f.defineSession(fs)
	return f
}

// defineConnection registers the server, account and session flags.
func (f *cliFlags) defineConnection(fs *flag.FlagSet) {
	fs.StringVar(&f.host, "host", "", "RDP server hostname or IP (optional with single-window -gui)")
	f.port = 3389
	fs.Func("port", "Decimal RDP port, 1 to 65535 (default 3389)", func(value string) error {
		n, err := strconv.ParseUint(value, 10, 16)
		if err != nil || n == 0 {
			return errors.New("expected a decimal port from 1 to 65535")
		}
		f.port = int(n)
		return nil
	})
	fs.StringVar(&f.user, "user", "", "Username (defaults to local OS user)")
	fs.StringVar(&f.pass, "pass", "", "Password")
	fs.StringVar(&f.domain, "domain", "", "Windows domain")
	fs.StringVar(&f.cookie, "cookie", "", "Routing cookie")
	fs.BoolVar(&f.requireNLA, "require-nla", false, "Refuse to connect without NLA, so that the password is sent only through CredSSP")
	fs.BoolVar(&f.requireTLS, "require-tls", false, "Refuse Standard RDP Security, the mode without TLS")
	fs.BoolVar(&f.singleAuthAttempt, "single-auth-attempt", false, "Stop retrying after NLA sends credentials, to avoid account lockouts")
	fs.BoolVar(&f.admin, "admin", false, "Connect to the console (admin) session")
	fs.IntVar(&f.heartbeat, "heartbeat", 10, "Heartbeat timeout in seconds, 0 to disable (default 10)")
	fs.BoolVar(&f.autoReconnect, "auto-reconnect", true, "Enable automatic reconnection (default true)")
	fs.IntVar(&f.reconnectAttempts, "reconnect-attempts", 10, "Reconnect attempts per lost connection (0 = unlimited)")
	fs.BoolVar(&f.exitOnDisconnect, "exit-on-disconnect", false, "Stop the web viewer when its session is lost or cannot start, without offering Retry")
}

// defineDisplay registers the display, viewer and keyboard flags.
func (f *cliFlags) defineDisplay(fs *flag.FlagSet) {
	fs.Var(&f.displays, "display", "Display count N[,P] (1 to 16), P=primary index (default 0)")
	fs.IntVar(&f.depth, "depth", 32, "Color depth (8, 15, 16, 24, or 32)")
	fs.IntVar(&f.desktopScale, "desktop-scale", 0, "DPI scale: 100/125/150/175/200/225/250/300/350/400/450/500 (0 to disable)")
	fs.IntVar(&f.deviceScale, "device-scale", 0, "Device scale factor (100, 140, or 180)")
	fs.BoolVar(&f.noGfx, "no-gfx", false, "Disable RDPGFX graphics pipeline (EGFX)")
	fs.BoolVar(&f.noAvc, "no-avc", false, "Disable H.264/AVC codec in EGFX (force RemoteFX/ClearCodec)")
	fs.BoolVar(&f.noDPR, "no-dpr", false, "Use logical dimensions in single-display viewers (skip DPR scaling)")
	fs.BoolVar(&f.interpolate, "interpolate", false, "Use bilinear interpolation instead of nearest-neighbor (all viewers)")
	fs.BoolVar(&f.grabKeyboard, "grab-keyboard", true, "Send desktop shortcuts such as Meta and Alt+Tab to the remote while the desktop viewer has focus (Linux)")
	fs.StringVar(&f.keyboard, "keyboard", "scancode", "Keyboard input mode: scancode or unicode")
	fs.Var(&f.gui, "gui", "Graphical desktop viewer (optional: -gui WxH, e.g. -gui 1920x1080)")
	fs.Var(&f.web, "web", "Start web viewer (optional port, default 8080)")
}

// defineVisuals registers the flags for the server's visual effects.
func (f *cliFlags) defineVisuals(fs *flag.FlagSet) {
	fs.BoolVar(&f.wallpaper, "wallpaper", true, "Desktop wallpaper (default true)")
	fs.BoolVar(&f.windowDrag, "window-drag", true, "Show window contents while dragging (default true)")
	fs.BoolVar(&f.menuAnim, "menu-animations", true, "Menu animations (default true)")
	fs.BoolVar(&f.theming, "theming", true, "Visual themes / Aero/Luna (default true)")
	fs.BoolVar(&f.cursorShadow, "cursor-shadow", true, "Cursor shadow (default true)")
	fs.BoolVar(&f.cursorSettings, "cursor-settings", true, "Cursor blink settings (default true)")
	fs.BoolVar(&f.fontSmooth, "font-smoothing", true, "ClearType font smoothing (default true)")
	fs.BoolVar(&f.desktopComp, "desktop-composition", true, "Desktop composition / Aero Glass (default true)")
	fs.BoolVar(&f.disableVisuals, "disable-visuals", false, "Disable all visual effects (default false)")
}

// defineRedirects registers the clipboard, audio and device flags.
func (f *cliFlags) defineRedirects(fs *flag.FlagSet) {
	fs.BoolVar(&f.noClipboard, "no-clipboard", false, "Disable clipboard redirection")
	f.audioOut.cfg = rdp.AudioConfig{BufMs: 15, Stereo: true, MinRate: 44100}
	fs.Var(&f.audioOut, "audio-out", "Audio output: remote, or stereo,mono,hirate,lorate,Nms,pcm,Hz (default stereo,hirate,15ms)")
	f.audioIn.cfg = rdp.AudioConfig{BufMs: 5}
	fs.Var(&f.audioIn, "audio-in", "Audio input: stereo,mono,hirate,lorate,Nms,pcm,Hz (default mono,lorate,5ms)")
	fs.Var(&f.drives, "drive", "Share local directory as network drive (repeatable): d:/path or d:/path:ro")
	fs.Var(&f.serials, "serial", "Redirect serial port (repeatable): name:/dev/path (e.g. COM3:/dev/ttyUSB0)")
	fs.Var(&f.parallels, "parallel", "Redirect parallel port (repeatable): name:/dev/path (e.g. LPT1:/dev/lp0)")
	fs.Var(&f.printers, "printer", "Redirect printer (repeatable): name:/output/dir[:driver=X][:ipp=URL][:default]")
	fs.Var(&f.smartcard, "smartcard", "Enable smartcard redirection (optional: socket path)")
	fs.Var(&f.usb, "usb", "Redirect USB devices (repeatable): auto, *, vid:pid (hex) or bus,addr (decimal)")
	fs.BoolVar(&f.camera, "camera", false, "Enable webcam redirection via RDPECAM (web viewer only)")
}

// defineSession registers the logging, profiling and statistics flags.
func (f *cliFlags) defineSession(fs *flag.FlagSet) {
	fs.Var(&f.log, "log", "Enable logging (optional: comma-separated components, e.g. RDP,EGFX)")
	fs.StringVar(&f.logLevel, "log-level", "info", "Minimum log level: all, trace, debug, info, warn, error")
	fs.Var(&f.logFile, "log-file", "Write logs to file (default gopher-rdp.log)")
	fs.StringVar(&f.cpuProfile, "cpu-profile", "", "Write CPU profile to file (e.g. cpu.prof)")
	fs.StringVar(&f.memProfile, "mem-profile", "", "Write memory profile to file on exit (e.g. mem.prof)")
	fs.DurationVar(&f.stats, "stats", 0, "Print received bytes and frame times at this interval (e.g. 10s, at least 1s)")
}

// printUsage writes the -help text to standard error.
func printUsage() {
	fmt.Fprintf(os.Stderr, "gopher-rdp v%s %s/%s\n\n", version, runtime.GOOS, runtime.GOARCH)
	fmt.Fprint(os.Stderr, usageText)
}

// main runs the client and exits with its status. A process the
// multi-display GUI broker started runs its child window instead.
func main() {
	runGUIChild()
	os.Exit(run())
}

// run runs the client with the command line in [os.Args] and returns the
// exit status, after deferred work such as writing profiles is done.
func run() int {
	f := defineFlags(flag.CommandLine)
	flag.Usage = printUsage
	var exeDir string
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	args, config, code := commandLine(os.Args, exeDir)
	if args == nil {
		return code
	}
	// CommandLine exits the process itself on a parse error.
	_ = flag.CommandLine.Parse(args[1:])
	if flag.CommandLine.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "unexpected positional argument (use -host for the server and -help for usage)")
		return 2
	}
	if err := checkOutputs(f, config); err != nil {
		cliLogf("Error: %v", err)
		return 1
	}

	stopCPUProfile, err := startCPUProfile(f.cpuProfile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not create CPU profile: %v\n", err)
		return 1
	}
	defer stopCPUProfile()
	if f.memProfile != "" {
		defer writeMemProfile(f.memProfile)
	}
	logger, closeLog, err := newLogger(f)
	if err != nil {
		cliLogf("Failed to create %s: %v", logFileName(f), err)
		return 1
	}
	defer closeLog()
	startProfilingServer(logger)
	return runClient(f, logger)
}

// commandLine returns the arguments to parse: a config file's options,
// then the command line's, with the values of optional-value flags
// joined to them, and the config file it read, if any.
// Without -config it reads gopher-rdp.conf from exeDir, the executable's
// directory, or the working directory. It returns nil and an exit status
// when the program should stop: after -version or -help, when nothing is
// configured, or when the config file cannot be read.
func commandLine(osArgs []string, exeDir string) ([]string, *configSource, int) {
	args, configPath, code, done := scanArgs(osArgs)
	if done {
		return nil, nil, code
	}
	if configPath == "" {
		configPath = findConfigFile(exeDir)
	}
	if configPath == "" && len(args) == 1 {
		fmt.Fprintf(os.Stderr, "No config file or CLI options specified.\n")
		fmt.Fprintf(os.Stderr, "Place gopher-rdp.conf in the current directory, or use -config file, or pass CLI flags.\n")
		fmt.Fprintf(os.Stderr, "Run with -help for usage.\n")
		return nil, nil, 1
	}
	var config *configSource
	if configPath != "" {
		cfgArgs, info, err := parseConfigFile(configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config file error: %v\n", err)
			return nil, nil, 1
		}
		config = &configSource{path: configPath, info: info}
		// Config options come first, so the command line wins for
		// single-valued flags.
		args = slices.Concat(args[:1], cfgArgs, args[1:])
	}
	return args, config, 0
}

// checkOutputs refuses a log file or profile that is the config file,
// however its path is spelled, before any is opened. Only the outputs
// this run writes count: the log file needs -log.
func checkOutputs(f *cliFlags, config *configSource) error {
	if config == nil {
		return nil
	}
	outputs := []struct{ flag, path string }{
		{"-cpu-profile", f.cpuProfile},
		{"-mem-profile", f.memProfile},
	}
	if f.log.set && f.logFile.set {
		outputs = append(outputs, struct{ flag, path string }{"-log-file", logFileName(f)})
	}
	for _, out := range outputs {
		if out.path == "" {
			continue
		}
		if fi, err := os.Stat(out.path); err == nil && os.SameFile(config.info, fi) {
			return fmt.Errorf("%s %s would overwrite the config file %s", out.flag, out.path, config.path)
		}
	}
	return nil
}

// scanArgs removes -config, handles early exits and joins optional
// values. Consume required values even when they look like other flags.
// Leave the first positional argument and everything after it for Parse.
func scanArgs(osArgs []string) (args []string, configPath string, code int, done bool) {
	args = []string{osArgs[0]}
	for rest := osArgs[1:]; len(rest) > 0; {
		arg := rest[0]
		if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
			return append(args, rest...), configPath, 0, false
		}
		switch arg {
		case "-version", "--version":
			fmt.Printf("gopher-rdp v%s %s/%s\n", version, runtime.GOOS, runtime.GOARCH)
			return nil, "", 0, true
		case "-help", "--help", "-usage", "--usage":
			flag.Usage()
			return nil, "", 0, true
		}
		name, value, n := splitOption(rest)
		switch {
		case name == "config":
			if value == "" {
				fmt.Fprintln(os.Stderr, "-config requires a non-empty path")
				return nil, "", 2, true
			}
			configPath = value
		case n == 2 && flagKinds[name] == optionalValue:
			args = append(args, arg+"="+value)
		default:
			args = append(args, rest[:n]...)
		}
		rest = rest[n:]
	}
	return args, configPath, 0, false
}

// splitOption returns the name, value and number of arguments consumed.
// Only a size like WxH can follow -gui as a separate value.
func splitOption(args []string) (name, value string, n int) {
	name, value, inline := strings.Cut(strings.TrimPrefix(args[0][1:], "-"), "=")
	if inline || len(args) == 1 {
		return name, value, 1
	}
	switch flagKinds[name] {
	case booleanValue:
		return name, "", 1
	case optionalValue:
		next := args[1]
		if strings.HasPrefix(next, "-") || (name == "gui" && !strings.Contains(next, "x")) {
			return name, "", 1
		}
	case requiredValue:
		// Even a value starting with a dash belongs to this flag.
	}
	return name, args[1], 2
}

// findConfigFile returns gopher-rdp.conf in exeDir, else in the working
// directory, or "" when neither exists.
func findConfigFile(exeDir string) string {
	if exeDir != "" {
		def := filepath.Join(exeDir, "gopher-rdp.conf")
		if _, err := os.Stat(def); err == nil {
			return def
		}
	}
	if _, err := os.Stat("gopher-rdp.conf"); err == nil {
		return "gopher-rdp.conf"
	}
	return ""
}

// startCPUProfile starts a CPU profile written to path, when path is
// set, and returns the function that finishes it.
func startCPUProfile(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return func() {
		pprof.StopCPUProfile()
		if err := f.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "could not write CPU profile: %v\n", err)
			return
		}
		fmt.Fprintf(os.Stderr, "CPU profile written to %s\n", path)
	}, nil
}

// writeMemProfile writes a heap profile to path.
func writeMemProfile(path string) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not create memory profile: %v\n", err)
		return
	}
	runtime.GC()
	if err := errors.Join(pprof.WriteHeapProfile(f), f.Close()); err != nil {
		fmt.Fprintf(os.Stderr, "could not write memory profile: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "Memory profile written to %s\n", path)
}

// startProfilingServer serves profilingHandler on profilingAddr for go
// tool pprof, logging why it stops, such as when the port is taken.
func startProfilingServer(logger *slog.Logger) {
	srv := &http.Server{Addr: profilingAddr, Handler: profilingHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			logger.Debug("profiling server stopped", "err", err)
		}
	}()
}

// profilingHandler serves the net/http/pprof profiles. It answers only
// requests addressed to a loopback name, so a web page cannot reach it
// through DNS rebinding, and it leaves out the command line, which can
// hold the password.
func profilingHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", httppprof.Index)
	mux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", httppprof.Trace)
	return loopbackOnly(mux)
}

// loopbackOnly refuses requests whose Host is not a loopback name.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		switch host {
		case "localhost", "127.0.0.1", "::1":
			next.ServeHTTP(w, r)
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	})
}

// logFileName returns the -log-file name, gopher-rdp.log by default.
func logFileName(f *cliFlags) string {
	if name := f.logFile.val; name != "" && name != "true" {
		return name
	}
	return "gopher-rdp.log"
}

// newLogger returns the logger -log asks for, silent without it, and
// the function that closes its log file.
func newLogger(f *cliFlags) (*slog.Logger, func(), error) {
	if !f.log.set {
		return slog.New(slog.DiscardHandler), func() {}, nil
	}
	var out io.Writer = os.Stderr
	closeLog := func() {}
	if f.logFile.set {
		name := logFileName(f)
		file, err := os.Create(name)
		if err != nil {
			return nil, nil, err
		}
		out = file
		closeLog = func() {
			if err := file.Close(); err != nil {
				cliLogf("Failed to close %s: %v", name, err)
			}
		}
		f.logOut = file
	}
	comps := f.log.val // "" means all, "RDP,EGFX" means filter
	if comps == "" || comps == "true" {
		comps = "all"
	}
	return slog.New(NewFilterHandler(out, comps, parseLogLevel(f.logLevel))), closeLog, nil
}

// runClient builds the options and runs the web viewer, the desktop
// viewer, the connection form or a terminal-only session.
func runClient(f *cliFlags, logger *slog.Logger) int {
	// A single-window GUI asks for a missing host or password in a form.
	useForm := f.gui.set && !f.web.set && (!f.displays.set || f.displays.count <= 1) &&
		(f.host == "" || f.pass == "")
	if f.host == "" && !useForm {
		cliLogf("Error: -host is required (set in config file or pass -host)")
		return 1
	}
	opts, monitors, err := buildOptions(f, logger)
	if err != nil {
		cliLogf("Error: %v", err)
		return 1
	}
	webAddr := f.web.val
	if f.web.set && (webAddr == "" || webAddr == "true") {
		webAddr = "8080"
	}
	if err := errors.Join(checkModes(f, webAddr), checkStats(f.stats)); err != nil {
		cliLogf("Error: %v", err)
		return 1
	}
	stop := watchStopSignals()
	if webAddr != "" {
		return serveWeb(webAddr, opts, monitors, logger, f, stop)
	}
	if f.gui.set {
		if err := applyGUISize(f, opts, monitors); err != nil {
			cliLogf("Error: %v", err)
			return 1
		}
	}
	return runSession(f, opts, monitors, logger, useForm, stop)
}

// buildOptions turns the flags into client options and the monitor
// layout: one 1600x900 monitor, or -display monitors whose sizes the
// viewers fill in.
func buildOptions(f *cliFlags, logger *slog.Logger) (*rdp.Options, []rdp.MonitorConfig, error) {
	kbMode, err := keyboardMode(f.keyboard)
	if err != nil {
		return nil, nil, err
	}
	depth, err := flagUint16("depth", f.depth)
	if err != nil {
		return nil, nil, err
	}
	desktopScale, err := flagUint16("desktop-scale", f.desktopScale)
	if err != nil {
		return nil, nil, err
	}
	deviceScale, err := flagUint16("device-scale", f.deviceScale)
	if err != nil {
		return nil, nil, err
	}
	heartbeat, err := flagSeconds("heartbeat", f.heartbeat)
	if err != nil {
		return nil, nil, err
	}
	monitors := displayMonitors(f.displays)
	visuals := !f.disableVisuals
	opts := &rdp.Options{
		Logger:   logger,
		Host:     f.host,
		Port:     f.port,
		Username: f.user,
		Password: f.pass,
		Domain:   f.domain,
		// The viewers copy the options for a form, a Retry and a new
		// layout, so every connection of the run keeps these controls.
		RequireNLA:        f.requireNLA,
		RequireTLS:        f.requireTLS,
		SingleAuthAttempt: f.singleAuthAttempt,
		// Until a viewer knows the monitor sizes, the desktop is the
		// default monitor's size.
		Width:                1600,
		Height:               900,
		Depth:                depth,
		DesktopScaleFactor:   uint32(desktopScale),
		DeviceScaleFactor:    uint32(deviceScale),
		Cookie:               f.cookie,
		ConsoleSession:       f.admin,
		Clipboard:            !f.noClipboard,
		ClipboardFiles:       !f.noClipboard && f.gui.set && !f.web.set && len(monitors) <= 1,
		AudioOut:             f.audioOut.config(),
		AudioIn:              f.audioIn.config(),
		RemoteAudio:          f.audioOut.remote,
		Drives:               []rdp.DriveRedirect(f.drives),
		Serials:              []rdp.SerialRedirect(f.serials),
		Parallels:            []rdp.ParallelRedirect(f.parallels),
		Printers:             []rdp.PrinterRedirect(f.printers),
		USBDevices:           []rdp.USBRedirect(f.usb),
		Wallpaper:            f.wallpaper && visuals,
		FullWindowDrag:       f.windowDrag && visuals,
		MenuAnimations:       f.menuAnim && visuals,
		Theming:              f.theming && visuals,
		CursorShadow:         f.cursorShadow && visuals,
		CursorSettings:       f.cursorSettings && visuals,
		FontSmoothing:        f.fontSmooth && visuals,
		DesktopComposition:   f.desktopComp && visuals,
		GFX:                  !f.noGfx,
		NoAVC:                f.noAvc,
		NoDPR:                f.noDPR,
		Interpolate:          f.interpolate,
		GrabKeyboard:         f.grabKeyboard,
		Camera:               f.camera,
		KeyboardMode:         kbMode,
		HeartbeatTimeout:     heartbeat,
		AutoReconnect:        f.autoReconnect,
		MaxReconnectAttempts: f.reconnectAttempts,
		Smartcard:            smartcardRedirect(f.smartcard),
	}
	// A single monitor needs no layout.
	if len(monitors) > 1 {
		opts.Monitors = monitors
	}
	return opts, monitors, nil
}

// displayMonitors returns one 1600x900 monitor, or the -display
// monitors with unknown sizes and the chosen primary.
func displayMonitors(d displayFlag) []rdp.MonitorConfig {
	if !d.set {
		return []rdp.MonitorConfig{{Width: 1600, Height: 900, Primary: true}}
	}
	monitors := make([]rdp.MonitorConfig, d.count)
	monitors[d.primary].Primary = true
	return monitors
}

// smartcardRedirect returns the -smartcard redirection, with pcscd's
// usual socket when the flag names none, or nil without the flag.
func smartcardRedirect(f optionalString) *rdp.SmartcardRedirect {
	if !f.set {
		return nil
	}
	sockPath := f.val
	if sockPath == "" || sockPath == "true" {
		sockPath = "/var/run/pcscd/pcscd.comm"
	}
	return &rdp.SmartcardRedirect{SocketPath: sockPath}
}

// keyboardMode reads the -keyboard flag.
func keyboardMode(s string) (rdp.KeyboardMode, error) {
	switch strings.ToLower(s) {
	case "scancode", "":
		return rdp.KeyboardScancode, nil
	case "unicode":
		return rdp.KeyboardUnicode, nil
	default:
		return 0, errors.New("-keyboard must be 'scancode' or 'unicode'")
	}
}

// flagUint16 converts the value of the named flag, refusing one that
// does not fit 16 bits.
func flagUint16(name string, v int) (uint16, error) {
	if v < 0 || v > math.MaxUint16 {
		return 0, fmt.Errorf("-%s %d is out of range", name, v)
	}
	return uint16(v), nil
}

// flagSeconds converts a flag's whole seconds to a duration, refusing a
// negative count and one too large for a [time.Duration].
func flagSeconds(name string, v int) (time.Duration, error) {
	if v < 0 || int64(v) > math.MaxInt64/int64(time.Second) {
		return 0, fmt.Errorf("-%s %d is out of range", name, v)
	}
	return time.Duration(v) * time.Second, nil
}

// checkModes refuses flag combinations the viewers do not support.
func checkModes(f *cliFlags, webAddr string) error {
	switch {
	case f.displays.set && webAddr == "" && !f.gui.set:
		return errors.New("-display requires -web or -gui mode")
	case f.audioIn.set && f.gui.set:
		return errors.New("-audio-in is not supported with -gui (use -web for microphone input)")
	case f.exitOnDisconnect && f.gui.set && webAddr == "":
		return errors.New("-exit-on-disconnect is not supported with -gui, whose window stays open to show the reason")
	case f.gui.set && !guiAvailable:
		return errors.New("-gui requires a build with GUI support (build with -tags gui)")
	}
	return nil
}

// serveWeb runs the web viewer on addr until its session ends or stop
// asks the program to end. With several monitors the dispatcher connects
// when the first browser tab does; with one, the connection waits for
// the browser's resolution. It returns 1 if the last session could not
// start or was lost.
func serveWeb(addr string, opts *rdp.Options, monitors []rdp.MonitorConfig, logger *slog.Logger, f *cliFlags, stop *stopSignal) int {
	addr = web.ListenAddr(addr)
	token := rand.Text()
	session := &sessionLog{done: make(chan struct{}), stats: f.stats}
	handler, done := webViewer(opts, monitors, logger, session, f.exitOnDisconnect)
	if len(monitors) > 1 {
		cliLogf("Web viewer at http://%s/?token=%s (%d displays)", addr, token, len(monitors))
	} else {
		cliLogf("Web viewer at http://%s/?token=%s", addr, token)
	}
	srv := &http.Server{Addr: addr, Handler: web.WithSessionToken(handler, token), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		select {
		case <-done:
		case <-stop.done:
			session.stop(stop.line(""))
		}
		if err := srv.Close(); err != nil {
			cliLogf("Web server close failed: %v", err)
		}
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		cliLogf("Web server error: %v", err)
		return 1
	}
	session.end(session.cause(), stop.line("Disconnected (web viewer closed)"))
	return session.exitCode()
}

// webViewer returns the web viewer's handler and the channel that closes
// when it is to stop: at the end of the first session if exitOnDisconnect
// is set, and otherwise once its page closes. session watches the clients
// the viewer creates.
func webViewer(opts *rdp.Options, monitors []rdp.MonitorConfig, logger *slog.Logger,
	session *sessionLog, exitOnDisconnect bool) (http.Handler, <-chan struct{}) {
	var d *web.Dispatcher
	options := []web.ViewerOption{web.OnConnectFailure(func(err error) {
		session.connectFailed(err)
		if exitOnDisconnect && d != nil {
			d.Close()
		}
	})}
	if !exitOnDisconnect {
		options = append(options, web.AllowRetry(session.waiting))
	}
	if len(monitors) <= 1 {
		return web.NewAutoWebHandler(opts, session.watch, options...)
	}
	monRects := make([]web.MonitorRect, len(monitors))
	for i, m := range monitors {
		monRects[i] = web.MonitorRect{
			Index: i, X: m.X, Y: m.Y,
			Width: m.Width, Height: m.Height, Primary: m.Primary,
		}
	}
	d = web.NewDispatcher(opts, monRects, logger, opts.KeyboardMode, session.watch, options...)
	return web.NewMultiMonitorHandler(d), d.Done()
}

// guiSize reads the -gui WxH window size, 1600x900 by default.
func guiSize(val string) (int, int) {
	w, h := 1600, 900
	ws, hs, ok := strings.Cut(val, "x")
	if !ok {
		return w, h
	}
	if pw, err := strconv.Atoi(ws); err == nil && pw > 0 {
		w = pw
	}
	if ph, err := strconv.Atoi(hs); err == nil && ph > 0 {
		h = ph
	}
	return w, h
}

// applyGUISize sizes the desktop for the desktop viewer. Several
// monitors each get the -gui size, as the session can use it: an even
// width and sides of at least 200 pixels. One window's size is logical, so
// the desktop is that size times the device pixel ratio, unless
// -no-dpr fixes the ratio at 1, and each remote pixel is one screen
// pixel, as in the web viewer.
func applyGUISize(f *cliFlags, opts *rdp.Options, monitors []rdp.MonitorConfig) error {
	guiW, guiH := guiSize(f.gui.val)
	w, h := float64(guiW), float64(guiH)
	if len(monitors) > 1 {
		monW, monH := disp.MonitorSize(int64(guiW), int64(guiH))
		if guiW > int(monW)+1 || guiH > int(monH) {
			return fmt.Errorf("monitor size %dx%d is too large", guiW, guiH)
		}
		// -display monitors have no size until now.
		for i := range monitors {
			monitors[i].Width, monitors[i].Height = int(monW), int(monH)
		}
		positionMonitors(monitors)
		opts.Monitors = shiftToPrimary(monitors)
		tw, mh := monitorBounds(monitors)
		w, h = float64(tw), float64(mh)
	} else {
		dpr := guiDPR()
		if f.noDPR {
			dpr = 1
		}
		w, h = math.Round(w*dpr), math.Round(h*dpr)
	}
	if w > math.MaxUint16 || h > math.MaxUint16 {
		return fmt.Errorf("desktop size %.0fx%.0f is too large", w, h)
	}
	opts.Width, opts.Height = uint16(w), uint16(h)
	return nil
}

// shiftToPrimary returns a copy of the monitors moved so that the
// primary monitor is at the origin, as MS-RDPBCGR requires.
func shiftToPrimary(monitors []rdp.MonitorConfig) []rdp.MonitorConfig {
	shifted := slices.Clone(monitors)
	var offX, offY int
	if i := slices.IndexFunc(shifted, func(m rdp.MonitorConfig) bool { return m.Primary }); i >= 0 {
		offX, offY = shifted[i].X, shifted[i].Y
	}
	for i := range shifted {
		shifted[i].X -= offX
		shifted[i].Y -= offY
	}
	return shifted
}

// runSession connects and runs the connection form, the desktop viewer
// or, without -gui, a terminal session. Each ends when stop asks the
// program to end, the viewers also with their window and the terminal
// session with a disconnect.
func runSession(f *cliFlags, opts *rdp.Options, monitors []rdp.MonitorConfig, logger *slog.Logger, useForm bool, stop *stopSignal) int {
	const windowClosed = "Disconnected by user (window closed)"
	session := &sessionLog{done: make(chan struct{}), stats: f.stats}
	if f.gui.set {
		setH264Decoder(opts, logger)
	}
	if useForm {
		// The window opens first and connects when the user submits
		// the form.
		client, err := runGUIForm(opts, int(opts.Width), int(opts.Height),
			func(o *rdp.Options) (*rdp.Client, error) {
				return connectClient(o, logger, false, session)
			}, session, stop.done)
		return session.finishGUI(client, err, stop.line(windowClosed))
	}
	session.setupStop = stop
	client, err := connectClient(opts, logger, !f.gui.set, session)
	if errors.Is(err, errSetupStopped) {
		session.end(nil, stop.line(""))
		return 0
	}
	if err != nil {
		return 1
	}
	if f.gui.set {
		if len(monitors) > 1 {
			cliLogf("Multi-display GUI: %d monitors", len(monitors))
		}
		w, h := client.FramebufferDims()
		if w == 0 || h == 0 {
			// A loss can clear the framebuffer before the window opens.
			w, h = int(opts.Width), int(opts.Height)
		}
		err := runGUI(client, opts, monitors, f.logOut, w, h, session, stop.done)
		return session.finishGUI(client, err, stop.line(windowClosed))
	}
	select {
	case <-stop.done:
		closeClient(client)
		session.end(client.DisconnectCause(), stop.line(""))
	case <-session.done:
		closeClient(client)
	}
	return 0
}

// closeClient closes the client and reports a failure.
func closeClient(client *rdp.Client) {
	if err := client.Close(); err != nil {
		cliLogf("Close failed: %v", err)
	}
}

// cliLogf prints a timestamped CLI message to stderr.
func cliLogf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(os.Stderr, "%s [GOPHER-RDP CLI] %s\n", time.Now().Format("2006-01-02 15:04:05"), msg)
}

// connectClient creates a client for opts, reports its connection events
// on the terminal and connects it. With logBitmaps it also logs bitmap
// updates, for runs without a viewer.
func connectClient(opts *rdp.Options, logger *slog.Logger, logBitmaps bool, session *sessionLog) (*rdp.Client, error) {
	// The viewer keeps the requested settings for Retry. Only the client
	// owns the dimensions and layout the server can change after Connect.
	opts = opts.Clone()
	// NewClient fills in defaults such as the user name; the hint below
	// depends on what was given.
	user, pass := opts.Username, opts.Password
	client, err := rdp.NewClient(opts)
	if err != nil {
		cliLogf("Failed to create client: %v", err)
		return nil, err
	}

	// In log-only mode, show bitmap update summary
	if logBitmaps {
		client.OnBitmap(func(update *rdp.BitmapUpdate) {
			logger.Debug("bitmap update",
				"component", "BITMAP",
				"width", update.Width,
				"height", update.Height,
				"x", update.X,
				"y", update.Y,
			)
		})
	}

	session.watch(client)

	cliLogf("Connecting to %s:%d as %s...", opts.Host, opts.Port, user)
	if err := session.setupStop.connect(client); err != nil {
		if errors.Is(err, errSetupStopped) {
			return nil, err
		}
		cliLogf("Connection failed: %v", err)
		if (user == "" || pass == "") && strings.Contains(strings.ToLower(err.Error()), "credssp") {
			cliLogf("Hint: server requires NLA (CredSSP) — provide -user and -pass, or disable NLA on the server")
			return nil, fmt.Errorf("%w; the server requires a user name and password", err)
		}
		return nil, err
	}
	cliLogf("Connected")
	return client, nil
}
