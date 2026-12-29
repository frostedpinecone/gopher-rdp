package rdp

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestOptionsClone checks the settings a second attempt starts with,
// including the monitor widths and smart card path validation can change.
func TestOptionsClone(t *testing.T) {
	saved := &Options{
		Host: "example.invalid", Width: 320, Height: 240, Username: "fixture",
		Monitors: []MonitorConfig{{Primary: true, Width: 321, Height: 240}},
		AudioIn:  &AudioConfig{BufMs: 42}, AudioOut: &AudioConfig{Stereo: true},
		Smartcard: &SmartcardRedirect{},
		Drives:    []DriveRedirect{{Name: "drive"}}, Serials: []SerialRedirect{{Name: "serial"}},
		Parallels: []ParallelRedirect{{Name: "port"}}, Printers: []PrinterRedirect{{Name: "printer"}},
		USBDevices: []USBRedirect{{VID: 1}}, Logger: slog.New(slog.DiscardHandler),
	}
	attempt := saved.Clone()
	if !reflect.DeepEqual(attempt, saved) || attempt.Logger != saved.Logger {
		t.Fatal("the copy changed the settings")
	}
	if attempt == saved || attempt.Smartcard == saved.Smartcard || attempt.AudioIn == saved.AudioIn || attempt.AudioOut == saved.AudioOut ||
		&attempt.Monitors[0] == &saved.Monitors[0] || &attempt.Drives[0] == &saved.Drives[0] ||
		&attempt.Serials[0] == &saved.Serials[0] || &attempt.Parallels[0] == &saved.Parallels[0] ||
		&attempt.Printers[0] == &saved.Printers[0] || &attempt.USBDevices[0] == &saved.USBDevices[0] {
		t.Fatal("the copy shares mutable settings")
	}
	attempt.Drives, attempt.Serials, attempt.Parallels, attempt.Printers = nil, nil, nil, nil
	client, err := NewClient(attempt)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if attempt.Monitors[0].Width != 320 || saved.Monitors[0].Width != 321 || attempt.Smartcard.SocketPath == "" || saved.Smartcard.SocketPath != "" {
		t.Fatal("validation did not normalize the client's own settings independently")
	}
}

// TestValidateDefaults fills in the port, screen, scale, smart card
// socket, logger and user name that a caller left out, and keeps the
// values it set.
func TestValidateDefaults(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	for _, tc := range []struct {
		name  string
		in    Options
		check func(*Options) bool
	}{
		{"port 0", Options{Port: 0}, func(o *Options) bool { return o.Port == 3389 }},
		{"port 1", Options{Port: 1}, func(o *Options) bool { return o.Port == 1 }},
		{"port 65535", Options{Port: 65535}, func(o *Options) bool { return o.Port == 65535 }},
		{"screen", Options{}, func(o *Options) bool { return o.Width == 1024 && o.Height == 768 && o.Depth == 32 }},
		{"set screen", Options{Width: 800, Height: 600, Depth: 16}, func(o *Options) bool {
			return o.Width == 800 && o.Height == 600 && o.Depth == 16
		}},
		{"device scale 140", Options{DeviceScaleFactor: 140}, func(o *Options) bool { return o.DeviceScaleFactor == 140 }},
		{"device scale 100", Options{DeviceScaleFactor: 100}, func(o *Options) bool { return o.DeviceScaleFactor == 100 }},
		{"device scale 180", Options{DeviceScaleFactor: 180}, func(o *Options) bool { return o.DeviceScaleFactor == 180 }},
		{"device scale 120", Options{DeviceScaleFactor: 120}, func(o *Options) bool { return o.DeviceScaleFactor == 0 }},
		{"desktop scale", Options{DesktopScaleFactor: 225}, func(o *Options) bool { return o.DesktopScaleFactor == 225 }},
		{"smart card socket", Options{Smartcard: &SmartcardRedirect{}}, func(o *Options) bool {
			return o.Smartcard.SocketPath == "/var/run/pcscd/pcscd.comm"
		}},
		{"set smart card socket", Options{Smartcard: &SmartcardRedirect{SocketPath: "/run/pcsc.sock"}}, func(o *Options) bool {
			return o.Smartcard.SocketPath == "/run/pcsc.sock"
		}},
		{"logger", Options{}, func(o *Options) bool { return o.Logger != nil }},
		{"set logger", Options{Logger: logger}, func(o *Options) bool { return o.Logger == logger }},
		{"set user", Options{Username: "alice"}, func(o *Options) bool { return o.Username == "alice" }},
		{"odd monitor width", Options{Monitors: []MonitorConfig{{Width: 1025, Height: 768, Primary: true}}}, func(o *Options) bool {
			return o.Monitors[0].Width == 1024
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.in
			o.Host = "server.example"
			if err := o.Validate(); err != nil || !tc.check(&o) {
				t.Fatalf("Validate = %v, options %+v", err, o)
			}
		})
	}
	if u, err := user.Current(); err == nil {
		o := Options{Host: "server.example"}
		if err := o.Validate(); err != nil || o.Username != u.Username {
			t.Fatalf("user %q, want the local user %q: %v", o.Username, u.Username, err)
		}
	}
}

// TestValidateErrors refuses a missing host, an unsupported desktop
// scale, a monitor layout without exactly one primary monitor at the
// origin, and redirected devices without a name or a usable local path.
// The defaults that follow the checks stay unset after an error.
func TestValidateErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		name string
		in   Options
		err  error  // matched with errors.Is when set
		text string // in the error otherwise
	}{
		{"no host", Options{Host: "-"}, ErrNoHost, ""},
		{"negative port", Options{Port: -1}, nil, "port -1"},
		{"port past 65535", Options{Port: 65536}, nil, "port 65536"},
		{"desktop scale", Options{DesktopScaleFactor: 110}, nil, "desktop-scale 110 is not supported"},
		{"negative heartbeat", Options{HeartbeatTimeout: -time.Second}, nil, "heartbeat timeout -1s is negative"},
		{"one-nanosecond heartbeat", Options{HeartbeatTimeout: time.Nanosecond}, nil, "heartbeat timeout 1ns is too short"},
		{"no primary monitor", Options{Monitors: []MonitorConfig{{Width: 800, Height: 600}}}, ErrMonitorPrimaryCount, ""},
		{"two primary monitors", Options{Monitors: []MonitorConfig{
			{Width: 800, Height: 600, Primary: true}, {Width: 800, Height: 600, Primary: true},
		}}, ErrMonitorPrimaryCount, ""},
		{"primary monitor off the origin", Options{Monitors: []MonitorConfig{
			{Width: 800, Height: 600}, {X: 0, Y: 600, Width: 800, Height: 600, Primary: true},
		}}, ErrMonitorPrimaryPosition, ""},
		{"primary monitor off the origin in x", Options{Monitors: []MonitorConfig{
			{X: 800, Width: 800, Height: 600, Primary: true},
		}}, ErrMonitorPrimaryPosition, ""},
		{"drive without a name", Options{Drives: []DriveRedirect{{LocalPath: dir}}}, ErrDriveNameRequired, ""},
		{"missing drive", Options{Drives: []DriveRedirect{{Name: "d", LocalPath: missing}}}, fs.ErrNotExist, ""},
		{"drive on a file", Options{Drives: []DriveRedirect{{Name: "d", LocalPath: file}}}, nil, "is not a directory"},
		{"second drive", Options{Drives: []DriveRedirect{{Name: "d", LocalPath: dir}, {LocalPath: dir}}}, ErrDriveNameRequired, ""},
		{"serial without a name", Options{Serials: []SerialRedirect{{Path: os.DevNull}}}, nil, "serial 0: name is required"},
		{"parallel without a name", Options{Parallels: []ParallelRedirect{{Path: os.DevNull}}}, nil, "parallel 0: name is required"},
		{"printer without a name", Options{Printers: []PrinterRedirect{{OutputDir: dir}}}, nil, "printer 0: name is required"},
		{"printer without output", Options{Printers: []PrinterRedirect{{Name: "p"}}}, nil, "at least one of output directory or IPP URL"},
		{"missing printer directory", Options{Printers: []PrinterRedirect{{Name: "p", OutputDir: missing}}}, fs.ErrNotExist, ""},
		{"printer directory on a file", Options{Printers: []PrinterRedirect{{Name: "p", OutputDir: file}}}, nil, "is not a directory"},
		{"second printer", Options{Printers: []PrinterRedirect{{Name: "p", IPPURL: "ipp://printer.example/"}, {Name: "q"}}}, nil, `printer "q"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.in
			if o.Host == "-" {
				o.Host = ""
			} else {
				o.Host = "server.example"
			}
			err := o.Validate()
			if err == nil || tc.err != nil && !errors.Is(err, tc.err) || tc.text != "" && !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("Validate = %v, want %v %q", err, tc.err, tc.text)
			}
			if o.Logger != nil || o.Username != "" {
				t.Fatalf("defaults applied after an error: logger %v, user %q", o.Logger, o.Username)
			}
		})
	}
}

// TestValidateHeartbeat accepts no heartbeat, the shortest timeout whose
// keep-alive interval is not zero, and the default, and keeps each.
func TestValidateHeartbeat(t *testing.T) {
	for _, d := range []time.Duration{0, 2 * time.Nanosecond, 10 * time.Second} {
		o := Options{Host: "server.example", HeartbeatTimeout: d}
		if err := o.Validate(); err != nil || o.HeartbeatTimeout != d {
			t.Errorf("Validate with a %v heartbeat = %v, timeout now %v", d, err, o.HeartbeatTimeout)
		}
	}
}

// TestValidateRedirects accepts redirected devices with usable local
// paths: a directory for drives and printer output, a character device
// for serial ports and any existing path for parallel ports. Windows
// does not check port paths.
func TestValidateRedirects(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	valid := Options{
		Host:      "server.example",
		Drives:    []DriveRedirect{{Name: "a long drive name", LocalPath: dir}},
		Serials:   []SerialRedirect{{Name: "COM3", Path: os.DevNull}},
		Parallels: []ParallelRedirect{{Name: "LPT1", Path: file}},
		Printers:  []PrinterRedirect{{Name: "file", OutputDir: dir}, {Name: "ipp", IPPURL: "ipp://printer.example/"}},
	}
	if err := valid.Validate(); err != nil || valid.Drives[0].Name != "a long drive name" {
		t.Fatalf("Validate = %v, drive %q", err, valid.Drives[0].Name)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for _, tc := range []struct {
		name string
		in   Options
		err  error
		text string
	}{
		{"missing serial port", Options{Serials: []SerialRedirect{{Name: "COM3", Path: missing}}}, fs.ErrNotExist, `serial "COM3"`},
		{"serial port on a file", Options{Serials: []SerialRedirect{{Name: "COM3", Path: file}}}, nil, "is not a character device"},
		{"missing parallel port", Options{Parallels: []ParallelRedirect{{Name: "LPT1", Path: missing}}}, fs.ErrNotExist, `parallel "LPT1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.in
			o.Host = "server.example"
			err := o.Validate()
			if err == nil || tc.err != nil && !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("Validate = %v, want %v %q", err, tc.err, tc.text)
			}
		})
	}
}
