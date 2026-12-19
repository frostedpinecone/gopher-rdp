package main

import (
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// runMainEnv makes the test binary run the client's main instead of
// the tests, so that TestRun can run the program.
const runMainEnv = "GOPHER_RDP_TEST_RUN_MAIN"

// TestMain runs main when TestRun starts this binary as the program.
func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		os.Args = append([]string{"gopher-rdp"}, os.Args[1:]...)
		main()
	}
	os.Exit(m.Run())
}

// TestRun runs the program and checks its exit status and messages for
// command lines that end before a session starts, and that profiles are
// written when it exits early.
func TestRun(t *testing.T) {
	dir := t.TempDir()
	cpuProfile, memProfile := filepath.Join(dir, "cpu.prof"), filepath.Join(dir, "mem.prof")
	type runCase struct {
		args []string
		code int
		want string // in standard output and error
	}
	cases := []runCase{
		{nil, 1, "No config file or CLI options specified."},
		{[]string{"-version"}, 0, "gopher-rdp v" + version},
		{[]string{"-help"}, 0, "Usage: gopher-rdp [options]"},
		{[]string{"-nope"}, 2, "flag provided but not defined: -nope"},
		{[]string{"-config", "missing.conf"}, 1, "config file error"},
		{[]string{"-user", "alice"}, 1, "Error: -host is required"},
		{[]string{"-host", "h", "-keyboard", "qwerty"}, 1, "Error: -keyboard must be"},
		{[]string{"-host", "h", "-depth", "70000"}, 1, "Error: -depth 70000 is out of range"},
		{[]string{"-host", "h", "-display", "2"}, 1, "Error: -display requires -web or -gui mode"},
		{[]string{"-host", "h", "-log", "-log-file", "missing/s.log"}, 1, "Failed to create missing/s.log"},
		{[]string{"-host", "127.0.0.1", "-port", "1", "-user", "alice", "-pass", "x"}, 1,
			"Connecting to 127.0.0.1:1 as alice..."},
		{[]string{"-cpu-profile", cpuProfile, "-user", "alice"}, 1, "CPU profile written to " + cpuProfile},
		{[]string{"-mem-profile", memProfile, "-user", "alice"}, 1, "Memory profile written to " + memProfile},
		{[]string{"-cpu-profile", "missing/cpu.prof", "-host", "h"}, 1, "could not create CPU profile"},
	}
	if !guiAvailable {
		// With the viewer, -gui alone would open the connection form.
		cases = append(cases, runCase{[]string{"-gui"}, 1, "Error: -gui requires a build with GUI support"})
	}
	for _, tc := range cases {
		cmd := exec.CommandContext(t.Context(), os.Args[0], tc.args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), runMainEnv+"=1", "GOPHER_RDP_LOG_FILE=")
		out, err := cmd.CombinedOutput()
		code := 0
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exitErr.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != tc.code || !strings.Contains(string(out), tc.want) {
			t.Errorf("gopher-rdp %q exited %d, want %d with %q:\n%s", tc.args, code, tc.code, tc.want, out)
		}
	}
	for _, path := range []string{cpuProfile, memProfile} {
		if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
			t.Fatalf("profile after an early exit: %v", err)
		}
	}
}

// parseFlags parses args, without the program name, into a fresh flag
// set.
func parseFlags(t *testing.T, args ...string) *cliFlags {
	t.Helper()
	fs := flag.NewFlagSet("gopher-rdp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := defineFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %q: %v", args, err)
	}
	return f
}

// TestCommandLine puts a config file's options before the command
// line's, finds gopher-rdp.conf in the working directory, removes
// -config, and stops with a status when there is nothing to run, the
// config file is unreadable, or -version was given.
func TestCommandLine(t *testing.T) {
	dir, exeDir := t.TempDir(), t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("other.conf", []byte("host h.example\nuser carol\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		conf string // gopher-rdp.conf in the working directory
		exe  string // gopher-rdp.conf beside the executable
		args []string
		want []string
		code int
	}{
		{"command line only", "", "", []string{"-host", "a", "-gui", "800x600"}, []string{"-host", "a", "-gui=800x600"}, 0},
		{"named config", "", "", []string{"-config", "other.conf", "-user", "dave"},
			[]string{"-host", "h.example", "-user", "carol", "-user", "dave"}, 0},
		{"named config with equals", "", "", []string{"-config=other.conf"}, []string{"-host", "h.example", "-user", "carol"}, 0},
		{"config in the working directory", "host w.example\n", "", nil, []string{"-host", "w.example"}, 0},
		{"config beside the executable wins", "host w.example\n", "host e.example\n", nil, []string{"-host", "e.example"}, 0},
		{"named config wins", "host w.example\n", "host e.example\n", []string{"-config", "other.conf"},
			[]string{"-host", "h.example", "-user", "carol"}, 0},
		{"-config without a value", "", "", []string{"-config"}, []string{"-config"}, 0},
		{"nothing to run", "", "", nil, nil, 1},
		{"missing config", "", "", []string{"-config", "missing.conf", "-host", "a"}, nil, 1},
		{"version", "", "", []string{"-host", "a", "-version"}, nil, 0},
		{"help", "", "", []string{"-usage", "-host", "a"}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for path, content := range map[string]string{"gopher-rdp.conf": tc.conf, filepath.Join(exeDir, "gopher-rdp.conf"): tc.exe} {
				os.Remove(path)
				if content == "" {
					continue
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, code := commandLine(append([]string{"gopher-rdp"}, tc.args...), exeDir)
			if tc.want == nil && got != nil || tc.want != nil && !slices.Equal(got, append([]string{"gopher-rdp"}, tc.want...)) || code != tc.code {
				t.Fatalf("commandLine = %q, %d; want %q, %d", got, code, tc.want, tc.code)
			}
		})
	}
}

// TestJoinOptionalValues joins a separate value to the flags that also
// work alone, and leaves a value that looks like a flag, a -gui value
// without an x, and other flags' values alone.
func TestJoinOptionalValues(t *testing.T) {
	for _, tc := range []struct {
		args, want []string
	}{
		{[]string{"-gui", "800x600", "-web", "9000"}, []string{"-gui=800x600", "-web=9000"}},
		{[]string{"-gui", "big"}, []string{"-gui", "big"}},
		{[]string{"-log", "NLA", "-log-file", "s.log"}, []string{"-log=NLA", "-log-file=s.log"}},
		{[]string{"-audio-out", "remote", "-audio-in", "stereo", "-smartcard", "/run/pcsc"},
			[]string{"-audio-out=remote", "-audio-in=stereo", "-smartcard=/run/pcsc"}},
		{[]string{"-log", "-host", "a"}, []string{"-log", "-host", "a"}},
		{[]string{"-host", "a", "-log"}, []string{"-host", "a", "-log"}},
		{[]string{"-user", "x", "-pass", "y"}, []string{"-user", "x", "-pass", "y"}},
	} {
		got := joinOptionalValues(append([]string{"gopher-rdp"}, tc.args...))
		if !slices.Equal(got[1:], tc.want) {
			t.Errorf("joinOptionalValues(%q) = %q, want %q", tc.args, got[1:], tc.want)
		}
	}
}

// TestBuildOptions turns flags into client options and refuses an
// unknown keyboard mode and numbers that do not fit their fields.
func TestBuildOptions(t *testing.T) {
	f := parseFlags(t, "-host", "h", "-port", "4000", "-user", "u", "-pass", "p", "-domain", "d", "-cookie", "c",
		"-depth", "16", "-desktop-scale", "150", "-device-scale", "140", "-keyboard", "Unicode",
		"-no-clipboard", "-audio-out=remote", "-audio-in=stereo", "-admin", "-no-gfx", "-no-avc", "-no-dpr",
		"-interpolate", "-grab-keyboard=false", "-camera", "-heartbeat", "7", "-auto-reconnect=false",
		"-reconnect-attempts", "3", "-smartcard", "-theming=false", "-drive", "d:/tmp", "-usb", "1234:5678")
	opts, monitors, err := buildOptions(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := rdp.Options{
		Host: "h", Port: 4000, Username: "u", Password: "p", Domain: "d", Cookie: "c",
		Width: 1600, Height: 900, Depth: 16, DesktopScaleFactor: 150, DeviceScaleFactor: 140,
		KeyboardMode: rdp.KeyboardUnicode, ConsoleSession: true, RemoteAudio: true,
		NoAVC: true, NoDPR: true, Interpolate: true, Camera: true, HeartbeatTimeout: 7e9, MaxReconnectAttempts: 3,
		Wallpaper: true, FullWindowDrag: true, MenuAnimations: true, CursorShadow: true,
		CursorSettings: true, FontSmoothing: true, DesktopComposition: true,
	}
	got := *opts
	if got.AudioOut != nil || got.AudioIn == nil || *got.AudioIn != (rdp.AudioConfig{BufMs: 5, Stereo: true}) ||
		got.Smartcard == nil || got.Smartcard.SocketPath != "/var/run/pcscd/pcscd.comm" ||
		len(got.Drives) != 1 || len(got.USBDevices) != 1 || got.Monitors != nil ||
		len(monitors) != 1 || monitors[0] != (rdp.MonitorConfig{Width: 1600, Height: 900, Primary: true}) {
		t.Fatalf("options %+v, monitors %+v", got, monitors)
	}
	got.AudioIn, got.Smartcard, got.Drives, got.USBDevices = nil, nil, nil, nil
	if !optionsEqual(got, want) {
		t.Fatalf("options\n%+v\nwant\n%+v", got, want)
	}

	if opts, _, err := buildOptions(parseFlags(t, "-host", "h"), nil); err != nil || opts.Smartcard != nil {
		t.Fatalf("smart card without -smartcard: %+v, %v", opts.Smartcard, err)
	}
	opts, _, err = buildOptions(parseFlags(t, "-host", "h", "-disable-visuals", "-wallpaper", "-smartcard=/run/s"), nil)
	if err != nil || opts.Wallpaper || opts.FullWindowDrag || opts.MenuAnimations || opts.Theming || opts.CursorShadow ||
		opts.CursorSettings || opts.FontSmoothing || opts.DesktopComposition || opts.Smartcard.SocketPath != "/run/s" ||
		!opts.Clipboard || !opts.GFX || !opts.GrabKeyboard || !opts.AutoReconnect || opts.KeyboardMode != rdp.KeyboardScancode ||
		opts.MaxReconnectAttempts != 10 {
		t.Fatalf("disable-visuals gave %+v, %v", opts, err)
	}
	opts, _, err = buildOptions(parseFlags(t, "-host", "h", "-reconnect-attempts", "0"), nil)
	if err != nil || opts.MaxReconnectAttempts != 0 || !opts.AutoReconnect {
		t.Fatalf("unlimited reconnects gave %d attempts, %t, %v", opts.MaxReconnectAttempts, opts.AutoReconnect, err)
	}

	for _, args := range [][]string{
		{"-keyboard", "qwerty"}, {"-depth", "65568"}, {"-depth", "-1"}, {"-desktop-scale", "-1"},
		{"-desktop-scale", "65536"}, {"-device-scale", "-1"},
	} {
		if _, _, err := buildOptions(parseFlags(t, args...), nil); err == nil || !strings.Contains(err.Error(), args[0]) {
			t.Errorf("buildOptions(%q) = %v", args, err)
		}
	}
	if opts, _, err := buildOptions(parseFlags(t, "-depth", "65535"), nil); err != nil || opts.Depth != 65535 {
		t.Errorf("-depth 65535 gave %v, %v", opts, err)
	}
}

// optionsEqual compares the comparable fields of two options.
func optionsEqual(a, b rdp.Options) bool {
	a.Logger, b.Logger = nil, nil
	return a.Host == b.Host && a.Port == b.Port && a.Username == b.Username && a.Password == b.Password &&
		a.Domain == b.Domain && a.Cookie == b.Cookie && a.Width == b.Width && a.Height == b.Height &&
		a.Depth == b.Depth && a.DesktopScaleFactor == b.DesktopScaleFactor && a.DeviceScaleFactor == b.DeviceScaleFactor &&
		a.KeyboardMode == b.KeyboardMode && a.ConsoleSession == b.ConsoleSession && a.Clipboard == b.Clipboard &&
		a.RemoteAudio == b.RemoteAudio && a.GFX == b.GFX && a.NoAVC == b.NoAVC && a.NoDPR == b.NoDPR &&
		a.Interpolate == b.Interpolate && a.GrabKeyboard == b.GrabKeyboard && a.Camera == b.Camera &&
		a.HeartbeatTimeout == b.HeartbeatTimeout && a.AutoReconnect == b.AutoReconnect &&
		a.MaxReconnectAttempts == b.MaxReconnectAttempts && a.Wallpaper == b.Wallpaper &&
		a.FullWindowDrag == b.FullWindowDrag && a.MenuAnimations == b.MenuAnimations && a.Theming == b.Theming &&
		a.CursorShadow == b.CursorShadow && a.CursorSettings == b.CursorSettings &&
		a.FontSmoothing == b.FontSmoothing && a.DesktopComposition == b.DesktopComposition
}

// TestDisplayLayout builds -display monitors with the given primary,
// sizes them from -gui and moves the primary monitor to the origin.
func TestDisplayLayout(t *testing.T) {
	f := parseFlags(t, "-host", "h", "-display", "3,1", "-gui=800x600")
	opts, monitors, err := buildOptions(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	unsized := []rdp.MonitorConfig{{}, {Primary: true}, {}}
	if !slices.Equal(monitors, unsized) || !slices.Equal(opts.Monitors, unsized) || opts.Width != 1600 || opts.Height != 900 {
		t.Fatalf("monitors %+v, layout %+v, desktop %dx%d", monitors, opts.Monitors, opts.Width, opts.Height)
	}
	if err := applyGUISize(f, opts, monitors); err != nil {
		t.Fatal(err)
	}
	wantMonitors := []rdp.MonitorConfig{
		{Width: 800, Height: 600}, {X: 800, Width: 800, Height: 600, Primary: true}, {X: 1600, Width: 800, Height: 600},
	}
	wantLayout := []rdp.MonitorConfig{
		{X: -800, Width: 800, Height: 600}, {Width: 800, Height: 600, Primary: true}, {X: 800, Width: 800, Height: 600},
	}
	if !slices.Equal(monitors, wantMonitors) || !slices.Equal(opts.Monitors, wantLayout) || opts.Width != 2400 || opts.Height != 600 {
		t.Fatalf("monitors %+v, layout %+v, desktop %dx%d", monitors, opts.Monitors, opts.Width, opts.Height)
	}
}

// openFiles counts this process's descriptors open on the file name in
// the working directory, or returns -1 where /proc/self/fd does not
// list them.
func openFiles(t *testing.T, name string) int {
	t.Helper()
	path, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	n := 0
	for _, fd := range fds {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && target == path {
			n++
		}
	}
	return n
}

// TestShiftToPrimary moves a layout so that the primary monitor is at
// the origin in both directions, without changing the input.
func TestShiftToPrimary(t *testing.T) {
	in := []rdp.MonitorConfig{{X: 10, Y: 20, Width: 5, Height: 5}, {X: 30, Y: 40, Width: 5, Height: 5, Primary: true}}
	want := []rdp.MonitorConfig{{X: -20, Y: -20, Width: 5, Height: 5}, {Width: 5, Height: 5, Primary: true}}
	if got := shiftToPrimary(in); !slices.Equal(got, want) || in[1].X != 30 {
		t.Fatalf("shiftToPrimary = %+v, input %+v", got, in)
	}
}

// TestGUISize reads -gui WxH, keeping the default for a part that is
// missing or not a positive number, and refuses a desktop that does not
// fit 16 bits. One window's size depends on the screen's pixel ratio,
// so builds with the viewer check only monitor layouts.
func TestGUISize(t *testing.T) {
	for _, tc := range []struct {
		gui  string
		w, h uint16
	}{
		{"", 1600, 900}, {"1920x1080", 1920, 1080}, {"1920", 1600, 900}, {"1920x", 1920, 900},
		{"0x-5", 1600, 900}, {"x700", 1600, 700}, {"65535x1", 65535, 1},
	} {
		if guiAvailable {
			break
		}
		args := []string{"-host", "h", "-gui"}
		if tc.gui != "" {
			args[2] += "=" + tc.gui
		}
		f := parseFlags(t, args...)
		opts, monitors, err := buildOptions(f, nil)
		if err == nil {
			err = applyGUISize(f, opts, monitors)
		}
		if err != nil || opts.Width != tc.w || opts.Height != tc.h {
			t.Errorf("-gui %q gave %v, %v", tc.gui, opts, err)
		}
	}
	tooLarge := [][]string{{"-display", "3", "-gui=30000x600"}}
	if !guiAvailable {
		tooLarge = append(tooLarge, []string{"-gui=65536x900"}, []string{"-gui=900x65536"})
	}
	for _, args := range tooLarge {
		f := parseFlags(t, append([]string{"-host", "h"}, args...)...)
		opts, monitors, _ := buildOptions(f, nil)
		if err := applyGUISize(f, opts, monitors); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Errorf("%q gave %v", args, err)
		}
	}
}

// TestCheckModes refuses -display without a viewer, a microphone with
// the desktop viewer, and the desktop viewer in a build without it.
func TestCheckModes(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		webAddr string
		err     string
	}{
		{[]string{"-host", "h"}, "", ""},
		{[]string{"-display", "2"}, "", "-display requires"},
		{[]string{"-display", "2"}, "8080", ""},
		{[]string{"-audio-in", "-web"}, "8080", ""},
		{[]string{"-audio-in", "-gui"}, "", "-audio-in is not supported"},
		{[]string{"-display", "2", "-gui"}, "", "-gui requires a build"},
	} {
		if guiAvailable && strings.HasPrefix(tc.err, "-gui") {
			tc.err = ""
		}
		err := checkModes(parseFlags(t, tc.args...), tc.webAddr)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("checkModes(%q, %q) = %v, want %q", tc.args, tc.webAddr, err, tc.err)
		}
	}
}

// TestAudioFlag reads audio options and refuses a sample rate that is
// negative or does not fit 32 bits.
func TestAudioFlag(t *testing.T) {
	a := audioFlag{cfg: rdp.AudioConfig{BufMs: 15}}
	if err := a.Set("mono,pcm,30ms,4294967295"); err != nil || a.config() == nil ||
		*a.config() != (rdp.AudioConfig{BufMs: 30, PCMOnly: true, MinRate: 4294967295}) {
		t.Fatalf("Set gave %+v, %v", a.cfg, err)
	}
	for _, opt := range []string{"-5", "4294967296", "loud", "-1ms"} {
		if err := (&audioFlag{}).Set(opt); err == nil {
			t.Errorf("Set(%q) accepted", opt)
		}
	}
}

// TestProfilingHandler serves profiles only to loopback names and never
// serves the command line, which can hold the password.
func TestProfilingHandler(t *testing.T) {
	h := profilingHandler()
	for _, tc := range []struct {
		host, path string
		status     int
	}{
		{"localhost:6060", "/debug/pprof/", http.StatusOK},
		{"127.0.0.1:6060", "/debug/pprof/", http.StatusOK},
		{"[::1]:6060", "/debug/pprof/symbol", http.StatusOK},
		{"localhost", "/debug/pprof/", http.StatusOK},
		{"localhost:6060", "/debug/pprof/cmdline", http.StatusNotFound},
		{"attacker.example:6060", "/debug/pprof/", http.StatusForbidden},
		{"attacker.example", "/debug/pprof/", http.StatusForbidden},
		{"localhost.attacker.example:6060", "/debug/pprof/", http.StatusForbidden},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		r.Host = tc.host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || strings.Contains(w.Body.String(), os.Args[0]) {
			t.Errorf("GET %s from %s = %d, want %d", tc.path, tc.host, w.Code, tc.status)
		}
	}
}

// TestNewLogger stays silent without -log, writes to the -log-file and
// keeps it for the viewer windows, and fails when the file cannot be
// created.
func TestNewLogger(t *testing.T) {
	t.Chdir(t.TempDir())
	logger, closeLog, err := newLogger(parseFlags(t, "-log-file"))
	if err != nil || logger.Enabled(t.Context(), 12) {
		t.Fatalf("logging without -log: %v", err)
	}
	closeLog()
	if _, err := os.Stat("gopher-rdp.log"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log file created without -log: %v", err)
	}

	f := parseFlags(t, "-log=NLA", "-log-level", "debug", "-log-file=s.log")
	logger, closeLog, err = newLogger(f)
	if err != nil {
		t.Fatal(err)
	}
	if f.logOut == nil || f.logOut.Name() != "s.log" {
		t.Fatalf("log file kept for the viewer windows: %v", f.logOut)
	}
	logger.Debug("kept", "component", "NLA")
	logger.Info("dropped", "component", "X224")
	closeLog()
	if n := openFiles(t, "s.log"); n > 0 {
		t.Fatalf("%d descriptors still open on the log file", n)
	}
	data, err := os.ReadFile("s.log")
	if err != nil || !strings.Contains(string(data), "[GOPHER-RDP NLA DEBUG] kept") || strings.Contains(string(data), "dropped") {
		t.Fatalf("log %q, %v", data, err)
	}
	logger, closeLog, err = newLogger(parseFlags(t, "-log=true", "-log-file=all.log"))
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("any component", "component", "X224")
	closeLog()
	if data, err := os.ReadFile("all.log"); err != nil || !strings.Contains(string(data), "any component") {
		t.Fatalf("-log=true kept %q, %v", data, err)
	}
	if _, _, err := newLogger(parseFlags(t, "-log", "-log-file=missing/s.log")); err == nil {
		t.Fatal("created a log file in a missing directory")
	}
	if name := logFileName(parseFlags(t, "-log-file")); name != "gopher-rdp.log" {
		t.Fatalf("default log file %q", name)
	}
}

// TestProfiles writes a CPU profile when it stops and a heap profile,
// and reports a CPU profile that cannot be created.
func TestProfiles(t *testing.T) {
	dir := t.TempDir()
	cpu, mem := filepath.Join(dir, "cpu.prof"), filepath.Join(dir, "mem.prof")
	stop, err := startCPUProfile(cpu)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	writeMemProfile(mem)
	for _, path := range []string{cpu, mem} {
		if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if _, err := startCPUProfile(filepath.Join(dir, "missing", "cpu.prof")); err == nil {
		t.Fatal("started a profile in a missing directory")
	}
	stop, err = startCPUProfile("")
	if err != nil {
		t.Fatal(err)
	}
	stop()
}
