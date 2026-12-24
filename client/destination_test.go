package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// destinationFlags follows profile selection, overrides and flag parsing
// without starting a session or opening a device.
func destinationFlags(t *testing.T, profile string, overrides ...string) (*cliFlags, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "test.conf")
	if err := os.WriteFile(file, []byte("host first.test\n"+profile), 0o600); err != nil {
		t.Fatal(err)
	}
	args, source, code := commandLine(append([]string{"client", "-config", file}, overrides...), "")
	if code != 0 || source == nil || source.path != file || len(args) < 2 {
		t.Fatalf("profile load returned status %d, args %q", code, args)
	}
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := defineFlags(fs)
	err := fs.Parse(args[1:])
	if err == nil && fs.NArg() != 0 {
		t.Fatalf("unparsed arguments %q", fs.Args())
	}
	return f, err
}

// TestProfileSwitches checks both forms of true, explicit false and a
// later override on each side of the profile/command-line boundary.
func TestProfileSwitches(t *testing.T) {
	for _, key := range []string{"no-dpr", "interpolate", "wallpaper", "admin"} {
		for _, value := range []string{"", " true", " false"} {
			t.Run(key+value, func(t *testing.T) {
				f, err := destinationFlags(t, key+value+"\nport 4090\n", "-host", "second.test", "-require-tls")
				if err != nil {
					t.Fatal(err)
				}
				got := map[string]bool{"no-dpr": f.noDPR, "interpolate": f.interpolate, "wallpaper": f.wallpaper, "admin": f.admin}
				if got[key] != (value != " false") || f.host != "second.test" || f.port != 4090 || !f.requireTLS {
					t.Errorf("%s%q set %t, %s:%d, require-tls %t", key, value, got[key], f.host, f.port, f.requireTLS)
				}
			})
		}
	}
	f, err := destinationFlags(t, "admin\nadmin false\nno-dpr true\n", "-no-dpr=false")
	if err != nil || f.admin || f.noDPR {
		t.Errorf("later false: admin %t, no-dpr %t, error %v", f.admin, f.noDPR, err)
	}
}

// TestDestinationPort runs the same decimal and range checks on both sources.
func TestDestinationPort(t *testing.T) {
	for _, tc := range []struct {
		text string
		want int // zero means invalid
	}{
		{"1", 1}, {"65535", 65535}, {"04000", 4000}, {"00889", 889},
		{"", 0}, {"0", 0}, {"-1", 0}, {"65536", 0}, {"+8", 0}, {"0x50", 0}, {"3_389", 0},
	} {
		for _, src := range []string{"profile", "cli"} {
			t.Run(src+"/"+tc.text, func(t *testing.T) {
				profile := "port " + tc.text + "\n"
				var flags []string
				if src == "cli" {
					profile, flags = "port 3391\n", []string{"-port", tc.text}
				}
				f, err := destinationFlags(t, profile, flags...)
				if tc.want == 0 {
					if err == nil {
						t.Errorf("accepted port %q as %d", tc.text, f.port)
					}
					return
				}
				if err != nil || f.port != tc.want {
					t.Errorf("port %q produced %d, %v, want %d", tc.text, f.port, err, tc.want)
				}
			})
		}
	}
}

// TestUSBSelection keeps automatic hotplug distinct from numeric pairs.
func TestUSBSelection(t *testing.T) {
	f, err := destinationFlags(t, "usb 1234:5678\nusb 3,9\nusb 0:5678\nusb 1234:0\n",
		"-usb", "auto", "-usb", "*", "-usb", "0,9", "-usb", "3,0")
	if err != nil {
		t.Fatal(err)
	}
	opts, _, err := buildOptions(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []rdp.USBRedirect{
		{VID: 0x1234, PID: 0x5678}, {BusNum: 3, DevAddr: 9}, {PID: 0x5678}, {VID: 0x1234},
		{}, {}, {DevAddr: 9}, {BusNum: 3},
	}
	if !slices.Equal(opts.USBDevices, want) {
		t.Fatalf("selectors %+v, want %+v", opts.USBDevices, want)
	}
	for _, pair := range []string{"0,0", "0000:0000", "00,000", "0:0"} {
		for _, src := range []string{"cli", "profile"} {
			profile := "usb 3,9\n"
			var flags []string
			if src == "cli" {
				flags = []string{"-usb", pair}
			} else {
				profile += "usb " + pair + "\n"
			}
			f, err := destinationFlags(t, profile, flags...)
			if err == nil || !slices.Equal(f.usb, want[1:2]) {
				t.Errorf("%s %q yielded %+v, %v, want rejection after the first selector", src, pair, f.usb, err)
			}
		}
	}
}
