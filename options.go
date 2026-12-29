package rdp

import (
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"runtime"
	"slices"
	"time"

	"github.com/frostedpinecone/gopher-rdp/protocol/egfx"
)

// LevelTrace is a custom slog level for per-tile/pixel diagnostic dumps.
const LevelTrace = slog.LevelDebug - 4

// KeyboardMode controls how keyboard input is sent to the server.
type KeyboardMode int

const (
	// KeyboardScancode sends physical scancodes; the remote layout
	// determines the characters.
	KeyboardScancode KeyboardMode = iota
	// KeyboardUnicode sends Unicode code points for printable characters,
	// so the local layout determines them.
	KeyboardUnicode
)

// Options configures one RDP client. Start with [DefaultOptions] for the
// library defaults. The command-line client selects its own defaults.
type Options struct {
	// Connection
	Host string // Target hostname or IP
	Port int    // Target port from 1 to 65535. Zero selects 3389.

	// Authentication
	Username string // Login username
	Password string // Login password
	Domain   string // Windows domain (optional)

	// RequireNLA refuses every path that would send the password outside
	// CredSSP: negotiation fallback, TLS-only selection, and legacy RDP Security.
	// The Client Info PDU that follows CredSSP then carries no password and
	// does not request automatic logon.
	RequireNLA bool
	// RequireTLS refuses Standard RDP Security, the only mode without TLS, and
	// leaves NLA optional. That mode never proves who the server is, so whoever
	// answers can read the password. By itself RequireTLS accepts any
	// certificate; VerifyPeerCertificate implies it.
	RequireTLS bool
	// VerifyPeerCertificate receives the server's raw certificate chain during
	// the TLS handshake. Returning an error stops that handshake before
	// credentials are sent and prevents further probes and automatic retries.
	// Setting it requires TLS, so that no server can skip the check.
	VerifyPeerCertificate func(rawCerts [][]byte) error
	// SingleAuthAttempt stops version probes and automatic retries when
	// NLA fails after credentials have reached the server. It still allows
	// recovery from an earlier network failure or a later session drop.
	SingleAuthAttempt bool

	// Display
	Width              uint16 // Desktop width in pixels
	Height             uint16 // Desktop height in pixels
	Depth              uint16 // Color depth (8, 15, 16, 24, or 32)
	DesktopScaleFactor uint32 // DPI scale percent (100–500, 0 = don't send)
	DeviceScaleFactor  uint32 // Device scale (100, 140, or 180, 0 = don't send)
	GFX                bool   // Enable RDPGFX graphics pipeline (EGFX)
	NoAVC              bool   // Disable H.264/AVC codec (force RemoteFX/ClearCodec)
	// NewH264Decoder makes the client offer H.264 and decode it into the
	// framebuffer and the bitmap callbacks. The client calls it for each
	// stream. An OnH264Frame callback takes precedence, NoAVC turns both off.
	NewH264Decoder func() (egfx.H264Decoder, error)
	NoDPR          bool // Use logical dimensions in a single-display viewer
	Interpolate    bool // Use bilinear interpolation instead of nearest-neighbor scaling
	GrabKeyboard   bool // Desktop viewer on Linux: send shortcuts such as Meta to the remote while focused

	// Experience (visual effects)
	Wallpaper          bool // Show desktop wallpaper
	FullWindowDrag     bool // Show window contents while dragging
	MenuAnimations     bool // Enable menu animations
	Theming            bool // Enable visual themes (Aero/Luna)
	CursorShadow       bool // Show cursor shadow
	CursorSettings     bool // Apply cursor blink settings
	FontSmoothing      bool // Enable ClearType font smoothing
	DesktopComposition bool // Enable Desktop Window Manager (Aero Glass)

	// Redirect
	Clipboard      bool               // Redirect clipboard (default: true)
	ClipboardFiles bool               // Allow explicit local file offers over the clipboard
	AudioOut       *AudioConfig       // Audio output config (nil = disabled)
	AudioIn        *AudioConfig       // Audio input config (nil = disabled)
	RemoteAudio    bool               // Audio plays on server instead of client (audio-mode:1)
	Drives         []DriveRedirect    // Redirect local directories as network drives
	Serials        []SerialRedirect   // Redirect local serial ports
	Parallels      []ParallelRedirect // Redirect local parallel ports
	Printers       []PrinterRedirect  // Redirect printers (save print jobs to files)
	Smartcard      *SmartcardRedirect // Smartcard redirection (nil = disabled)
	Camera         bool               // Webcam redirection via RDPECAM (web viewer only)
	USBDevices     []USBRedirect      // Redirect USB devices by VID/PID

	// Session
	ConsoleSession bool // Connect to the console (admin) session

	// Heartbeat — detects silent connection loss. Sends keepalive at half
	// the timeout. On Linux a quiet server is not taken for a lost one while
	// its computer acknowledges that at the TCP level. 0 = disabled; a
	// negative timeout, or one shorter than two nanoseconds, fails Validate.
	HeartbeatTimeout time.Duration // Max time without a sign of life before disconnect (default: 10s)

	// Auto-reconnect
	AutoReconnect        bool // Retry unexpected connection loss. See [Client.OnDisconnect].
	MaxReconnectAttempts int  // Attempts per lost connection (0 = unlimited). See [Client.OnReconnectAttempt].

	// Multi-monitor
	// When set, defines the pre-connect monitor topology sent via TS_UD_CS_MONITOR.
	// Up to [MaxMonitors] monitors may span 200 to 32766 pixels on each
	// axis. Exactly one monitor must be Primary and at position (0,0).
	// Multiple monitors require the server to advertise extended client
	// data support. Otherwise [Client.Connect] returns an error matching
	// both [ErrNotSupported] and [ErrMCSConnectFailed].
	// When nil, single-monitor behavior is used (Width x Height).
	// [Client.ResizeMulti] replaces it, so that a reconnect keeps the layout.
	Monitors []MonitorConfig

	// Logging
	Logger *slog.Logger // nil = silent (discard handler)

	// Input
	KeyboardMode KeyboardMode // Keyboard input mode (default: KeyboardScancode)

	// Advanced
	Cookie string // Routing cookie (optional)
}

// Clone makes independent settings for a connection, sharing only the
// logger and callbacks. Clone a saved configuration before passing it
// to [NewClient]. A running client can update its own options.
func (o *Options) Clone() *Options {
	out := *o
	out.Monitors = slices.Clone(o.Monitors)
	out.Drives = slices.Clone(o.Drives)
	out.Serials = slices.Clone(o.Serials)
	out.Parallels = slices.Clone(o.Parallels)
	out.Printers = slices.Clone(o.Printers)
	out.USBDevices = slices.Clone(o.USBDevices)
	if o.Smartcard != nil {
		out.Smartcard = new(*o.Smartcard)
	}
	if o.AudioIn != nil {
		out.AudioIn = new(*o.AudioIn)
	}
	if o.AudioOut != nil {
		out.AudioOut = new(*o.AudioOut)
	}
	return &out
}

// AudioConfig configures audio format filtering for output or input.
type AudioConfig struct {
	BufMs   int    // buffer/pre-buffer in ms
	Stereo  bool   // true = only accept channels >= 2
	MinRate uint32 // 0 = any, e.g. 44100 = reject lower sample rates
	PCMOnly bool   // true = reject ADPCM formats
}

// DriveRedirect configures a local directory to be shared as a network drive.
type DriveRedirect struct {
	Name      string // Friendly drive name. The wire DOS name may be shorter.
	LocalPath string // Local directory path to share
	ReadOnly  bool   // If true, the server cannot modify files
}

// SerialRedirect configures a local serial port for redirection.
type SerialRedirect struct {
	Name string // Port name on server (e.g. "COM3")
	Path string // Local device path (e.g. "/dev/ttyUSB0")
}

// ParallelRedirect configures a local parallel port for redirection.
type ParallelRedirect struct {
	Name string // Port name on server (e.g. "LPT1")
	Path string // Local device path (e.g. "/dev/lp0")
}

// PrinterRedirect configures a printer device for redirection.
// Print jobs are saved to OutputDir as .prn files and/or submitted via IPP.
// At least one of OutputDir or IPPURL must be set.
type PrinterRedirect struct {
	Name       string // Printer name visible on server
	DriverName string // Windows driver name (default: "MS Publisher Imagesetter")
	OutputDir  string // Directory to save print job files (empty = no file output)
	IPPURL     string // IPP printer URL (empty = no IPP submission)
	IsDefault  bool   // Announce as default printer
}

// SmartcardRedirect uses pcsc-lite on Linux and macOS or WinSCard on Windows.
type SmartcardRedirect struct {
	SocketPath string // pcscd socket path (default: /var/run/pcscd/pcscd.comm)
}

// USBRedirect configures a USB device for raw USB redirection (MS-RDPEUSB).
// Devices are matched by VID/PID. Use VID=0 and PID=0 to match by bus/address.
type USBRedirect struct {
	VID     uint16 // USB Vendor ID (0 = any)
	PID     uint16 // USB Product ID (0 = any)
	BusNum  uint8  // USB bus number (used when VID/PID are 0)
	DevAddr uint8  // USB device address (used when VID/PID are 0)
}

// Client Monitor Data limits (MS-RDPBCGR 2.2.1.3.6) apply to the
// virtual desktop as a whole, including on reconnect.
const (
	// MaxMonitors is the largest layout a connection can announce.
	MaxMonitors    = 16
	minMonitorSpan = 200
	maxMonitorSpan = 32766
)

// MonitorConfig describes a single monitor in a multi-monitor topology.
type MonitorConfig struct {
	X, Y          int  // Position in virtual desktop (pixels)
	Width, Height int  // Resolution (pixels)
	Primary       bool // Primary monitor (exactly one required)
}

// DefaultOptions returns Options with sensible defaults.
// The library enables theming, cursor effects and font smoothing.
// It disables wallpaper, full window dragging, menu animations and desktop
// composition to reduce bandwidth.
func DefaultOptions() *Options {
	return &Options{
		Logger:           slog.New(slog.DiscardHandler),
		Port:             3389,
		Width:            1600,
		Height:           900,
		Depth:            32,
		Clipboard:        true,
		Theming:          true,
		CursorShadow:     true,
		CursorSettings:   true,
		FontSmoothing:    true,
		HeartbeatTimeout: 10 * time.Second,
	}
}

// Validate checks the options and fills in defaults for what is left
// out: the port, screen size and depth, the smart card socket, a
// silent logger and the local user name. It refuses a missing host, an
// invalid port, an unsupported desktop scale, an invalid monitor count,
// position or desktop span, and devices without a name or usable path.
func (o *Options) Validate() error {
	if o.Host == "" {
		return ErrNoHost
	}
	if o.Width == 0 {
		o.Width = 1024
	}
	if o.Height == 0 {
		o.Height = 768
	}
	if o.Depth == 0 {
		o.Depth = 32
	}
	for _, check := range []func() error{o.checkPort, o.checkScale, o.checkHeartbeat, o.checkMonitors, o.checkRedirects} {
		if err := check(); err != nil {
			return err
		}
	}
	if o.Smartcard != nil && o.Smartcard.SocketPath == "" {
		o.Smartcard.SocketPath = "/var/run/pcscd/pcscd.comm"
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	// Default username to local OS user.
	// Servers use this for session routing and login screen display.
	if o.Username == "" {
		if u, err := user.Current(); err == nil {
			o.Username = u.Username
		}
	}
	return nil
}

// checkPort preserves the zero value as the default for Go callers.
func (o *Options) checkPort() error {
	if o.Port < 0 || o.Port > 65535 {
		return fmt.Errorf("port %d is out of range (1 to 65535, or 0 for the default)", o.Port)
	}
	if o.Port == 0 {
		o.Port = 3389
	}
	return nil
}

// checkScale accepts only the desktop scale factors Windows supports
// and drops a device scale factor other than 100, 140 or 180.
func (o *Options) checkScale() error {
	switch o.DesktopScaleFactor {
	case 0, 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, 500:
	default:
		return fmt.Errorf("desktop-scale %d is not supported; use 100, 125, 150, 175, 200, 225, 250, 300, 350, 400, 450, or 500", o.DesktopScaleFactor)
	}
	switch o.DeviceScaleFactor {
	case 0, 100, 140, 180:
	default:
		o.DeviceScaleFactor = 0
	}
	return nil
}

// checkHeartbeat refuses a negative heartbeat timeout and one so short
// that its keep-alive interval, half the timeout, rounds down to zero:
// the heartbeat's workers could not tick that often, and a ticker with no
// period panics. Zero turns the heartbeat off.
func (o *Options) checkHeartbeat() error {
	switch {
	case o.HeartbeatTimeout < 0:
		return fmt.Errorf("heartbeat timeout %v is negative; use 0 to turn the heartbeat off", o.HeartbeatTimeout)
	case o.HeartbeatTimeout > 0 && o.HeartbeatTimeout/2 == 0:
		return fmt.Errorf("heartbeat timeout %v is too short: its keep-alive interval, half of it, is zero", o.HeartbeatTimeout)
	}
	return nil
}

// checkMonitors normalizes the caller's widths only for a valid layout.
func (o *Options) checkMonitors() error {
	if len(o.Monitors) == 0 {
		return nil
	}
	if _, _, err := monitorDimensions(o.Monitors, nil); err != nil {
		return err
	}
	for i := range o.Monitors {
		m := &o.Monitors[i]
		m.Width &^= 1
	}
	return nil
}

// checkMonitorCount bounds a layout before it is copied or encoded.
func checkMonitorCount(count int) error {
	if count > MaxMonitors {
		return fmt.Errorf("%w: %d monitors exceed the limit of %d", errMonitorLayout, count, MaxMonitors)
	}
	return nil
}

// monitorSpan checks the combined desktop before narrowing it to the
// dimensions used by Connect Initial.
func monitorSpan(width, height int64) (uint16, uint16, error) {
	if width < minMonitorSpan || width > maxMonitorSpan || height < minMonitorSpan || height > maxMonitorSpan {
		return 0, 0, fmt.Errorf("%w: desktop %dx%d must span %d to %d pixels on each axis",
			errMonitorLayout, width, height, minMonitorSpan, maxMonitorSpan)
	}
	return uint16(width), uint16(height), nil
}

// checkRedirects requires every redirected drive, port and printer to
// have a name and a usable local path.
//
// Names are not truncated to 8 bytes: that limit belongs only to the
// PreferredDosName, which the device announcement derives separately
// (7 ASCII characters and a null). The full name is the DeviceData
// friendly name that Windows displays.
func (o *Options) checkRedirects() error {
	for i := range o.Drives {
		if err := checkDrive(o.Drives[i]); err != nil {
			return err
		}
	}
	for i, s := range o.Serials {
		if err := checkSerial(i, s); err != nil {
			return err
		}
	}
	for i, p := range o.Parallels {
		if err := checkParallel(i, p); err != nil {
			return err
		}
	}
	for i, pr := range o.Printers {
		if err := checkPrinter(i, pr); err != nil {
			return err
		}
	}
	return nil
}

// checkDrive requires a name and an existing local directory.
func checkDrive(d DriveRedirect) error {
	if d.Name == "" {
		return ErrDriveNameRequired
	}
	if err := requireDir(d.LocalPath); err != nil {
		return fmt.Errorf("drive %q: %w", d.Name, err)
	}
	return nil
}

// checkSerial requires a name and, outside Windows, a character device.
func checkSerial(i int, s SerialRedirect) error {
	if s.Name == "" {
		return fmt.Errorf("serial %d: name is required", i)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Stat(s.Path)
	if err != nil {
		return fmt.Errorf("serial %q: %w", s.Name, err)
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("serial %q: %s is not a character device", s.Name, s.Path)
	}
	return nil
}

// checkParallel requires a name and, outside Windows, an existing path.
func checkParallel(i int, p ParallelRedirect) error {
	if p.Name == "" {
		return fmt.Errorf("parallel %d: name is required", i)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if _, err := os.Stat(p.Path); err != nil {
		return fmt.Errorf("parallel %q: %w", p.Name, err)
	}
	return nil
}

// checkPrinter requires a name and an output directory, an IPP URL or
// both; an output directory must exist.
func checkPrinter(i int, pr PrinterRedirect) error {
	if pr.Name == "" {
		return fmt.Errorf("printer %d: name is required", i)
	}
	if pr.OutputDir == "" && pr.IPPURL == "" {
		return fmt.Errorf("printer %q: at least one of output directory or IPP URL is required", pr.Name)
	}
	if pr.OutputDir == "" {
		return nil
	}
	if err := requireDir(pr.OutputDir); err != nil {
		return fmt.Errorf("printer %q: %w", pr.Name, err)
	}
	return nil
}

// requireDir reports an error unless path is an existing directory.
func requireDir(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}
