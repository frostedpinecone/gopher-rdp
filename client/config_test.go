package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// TestParseConfigFile checks how config entries become command-line flags.
func TestParseConfigFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "basic key-value",
			content: "host 10.0.0.1\nport 3389\nuser admin\n",
			want:    []string{"-host", "10.0.0.1", "-port", "3389", "-user", "admin"},
		},
		{
			name:    "full-line comments and blanks",
			content: "# comment\nhost 10.0.0.1\n\n# another\nuser admin\n",
			want:    []string{"-host", "10.0.0.1", "-user", "admin"},
		},
		{
			name:    "inline comments",
			content: "host 10.0.0.1 # work server\nuser admin\t# main account\n",
			want:    []string{"-host", "10.0.0.1", "-user", "admin"},
		},
		{
			name:    "bool-style flags with value",
			content: "gui 1920x1080\naudio-out stereo,hirate,15ms\nlog RDPDR,EGFX\n",
			want:    []string{"-gui=1920x1080", "-audio-out=stereo,hirate,15ms", "-log=RDPDR,EGFX"},
		},
		{
			name:    "bool-style flags bare",
			content: "gui\naudio-out\nlog\n",
			want:    []string{"-gui", "-audio-out", "-log"},
		},
		{
			name:    "toggle true",
			content: "theming true\nfont-smoothing true\nwallpaper\n",
			want:    []string{"-theming=true", "-font-smoothing=true", "-wallpaper"},
		},
		{
			name:    "toggle false",
			content: "theming false\nwallpaper false\ngrab-keyboard false\n",
			want:    []string{"-theming=false", "-wallpaper=false", "-grab-keyboard=false"},
		},
		{
			name:    "bare-bool flags",
			content: "admin\nno-clipboard\nno-gfx false\n",
			want:    []string{"-admin", "-no-clipboard", "-no-gfx=false"},
		},
		{
			name:    "repeatable flags",
			content: "drive share:/home/user/dir\ndrive tmp:/tmp:ro\nserial COM3:/dev/ttyUSB0\n",
			want:    []string{"-drive", "share:/home/user/dir", "-drive", "tmp:/tmp:ro", "-serial", "COM3:/dev/ttyUSB0"},
		},
		{
			name:    "tab separated",
			content: "host\t10.0.0.1\nuser\tadmin\n",
			want:    []string{"-host", "10.0.0.1", "-user", "admin"},
		},
		{
			name:    "empty file",
			content: "",
			want:    nil,
		},
		{
			name:    "only comments",
			content: "# comment 1\n# comment 2\n",
			want:    nil,
		},
		{
			name:    "log-file with value",
			content: "log-file session.log\n",
			want:    []string{"-log-file=session.log"},
		},
		{
			name:    "log-file bare",
			content: "log-file\n",
			want:    []string{"-log-file"},
		},
		{
			name:    "value with a space before a tab",
			content: "pass a b\tc\n",
			want:    []string{"-pass", "a b\tc"},
		},
		{
			name:    "hash inside a value",
			content: "pass a#b\nhost h\t#tab comment\n",
			want:    []string{"-pass", "a#b", "-host", "h"},
		},
		{
			name:    "key without a value",
			content: "  host  \n",
			want:    []string{"-host", ""},
		},
		{
			name:    "bare-bool case",
			content: "admin TRUE\nno-gfx False\n",
			want:    []string{"-admin=true", "-no-gfx=false"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.conf")
			if err := os.WriteFile(path, []byte(tt.content), 0644); err != nil {
				t.Fatal(err)
			}
			got, _, err := parseConfigFile(path)
			if err != nil {
				t.Fatalf("parseConfigFile error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %v\nwant %v", got, tt.want)
			}
		})
	}
}

// TestParseConfigFileMissing reports a missing file.
func TestParseConfigFileMissing(t *testing.T) {
	_, _, err := parseConfigFile("/nonexistent/path.conf")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

// TestParseConfigFileBadBool refuses a plain boolean flag whose value is
// neither true nor false.
func TestParseConfigFileBadBool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.conf")
	if err := os.WriteFile(path, []byte("host h\nadmin maybe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if args, _, err := parseConfigFile(path); err == nil || !strings.Contains(err.Error(), `flag "admin"`) {
		t.Fatalf("parseConfigFile = %q, %v", args, err)
	}
}

// TestDriveFlag checks drive letters, the optional mode and empty fields.
func TestDriveFlag(t *testing.T) {
	var drives driveFlag
	for _, spec := range []string{"docs:/home/docs", "win:C:\\work:ro"} {
		if err := drives.Set(spec); err != nil {
			t.Fatalf("Set(%q): %v", spec, err)
		}
	}
	for _, spec := range []string{"share", ":/tmp", "docs:", "docs::ro"} {
		if err := drives.Set(spec); err == nil {
			t.Fatalf("accepted invalid drive %q", spec)
		}
	}
	want := driveFlag{
		{Name: "docs", LocalPath: "/home/docs"},
		{Name: "win", LocalPath: "C:\\work", ReadOnly: true},
	}
	if !reflect.DeepEqual(drives, want) {
		t.Fatalf("drives = %+v, want %+v", drives, want)
	}
}

// TestPrinterFlag checks output directories, IPP URLs and the driver
// and default options after either.
func TestPrinterFlag(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    rdp.PrinterRedirect
		wantErr bool
	}{
		{
			name:  "dir only",
			input: "MyPrn:/tmp/print",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print"},
		},
		{
			name:  "dir with default",
			input: "MyPrn:/tmp/print:default",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print", IsDefault: true},
		},
		{
			name:  "dir with driver and default",
			input: "MyPrn:/tmp/print:driver=HP LaserJet:default",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print", DriverName: "HP LaserJet", IsDefault: true},
		},
		{
			name:  "ipp only",
			input: "HPNet:ipp=http://cups:631/printers/hp",
			want:  rdp.PrinterRedirect{Name: "HPNet", IPPURL: "http://cups:631/printers/hp"},
		},
		{
			name:  "ipp only with default",
			input: "HPNet:ipp=http://cups:631/printers/hp:default",
			want:  rdp.PrinterRedirect{Name: "HPNet", IPPURL: "http://cups:631/printers/hp", IsDefault: true},
		},
		{
			name:  "ipp only with driver",
			input: "HPNet:ipp=http://cups:631/printers/hp:driver=MyDriver",
			want:  rdp.PrinterRedirect{Name: "HPNet", IPPURL: "http://cups:631/printers/hp", DriverName: "MyDriver"},
		},
		{
			name:  "dir and ipp",
			input: "MyPrn:/tmp/print:ipp=http://cups:631/printers/hp",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print", IPPURL: "http://cups:631/printers/hp"},
		},
		{
			name:  "dir and ipp with default",
			input: "MyPrn:/tmp/print:ipp=http://cups:631/printers/hp:default",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print", IPPURL: "http://cups:631/printers/hp", IsDefault: true},
		},
		{
			name:  "dir with driver before ipp",
			input: "MyPrn:/tmp/print:driver=HP:ipp=http://cups:631/printers/hp:default",
			want:  rdp.PrinterRedirect{Name: "MyPrn", OutputDir: "/tmp/print", DriverName: "HP", IPPURL: "http://cups:631/printers/hp", IsDefault: true},
		},
		{
			name:  "directory driver overrides the URL's",
			input: "P:/d:driver=A:ipp=http://h:631/q:driver=B",
			want:  rdp.PrinterRedirect{Name: "P", OutputDir: "/d", DriverName: "A", IPPURL: "http://h:631/q"},
		},
		{
			name:  "leftmost of two URL drivers",
			input: "P:ipp=http://h/q:driver=A:driver=B:default",
			want:  rdp.PrinterRedirect{Name: "P", IPPURL: "http://h/q", DriverName: "A", IsDefault: true},
		},
		{
			name:  "driver with a colon stays in the URL",
			input: "P:ipp=http://h/q:driver=a:b",
			want:  rdp.PrinterRedirect{Name: "P", IPPURL: "http://h/q:driver=a:b"},
		},
		{
			name:  "leftmost of two directory drivers",
			input: "P:/d:driver=A:default:driver=B",
			want:  rdp.PrinterRedirect{Name: "P", OutputDir: "/d", DriverName: "A", IsDefault: true},
		},
		{
			name:  "unknown option stays in the directory",
			input: "P:/d:x:default",
			want:  rdp.PrinterRedirect{Name: "P", OutputDir: "/d:x", IsDefault: true},
		},
		{
			name:    "empty",
			input:   "",
			wantErr: true,
		},
		{
			name:    "no name",
			input:   ":/tmp/print",
			wantErr: true,
		},
		{
			name:    "empty URL",
			input:   "P:ipp=:default",
			wantErr: true,
		},
		{
			name:    "options only",
			input:   "P:driver=X",
			wantErr: false,
			want:    rdp.PrinterRedirect{Name: "P", OutputDir: "driver=X"},
		},
		{
			name:    "no dir no ipp",
			input:   "MyPrn:",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pf printerFlag
			err := pf.Set(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(pf) != 1 {
				t.Fatalf("got %d entries, want 1", len(pf))
			}
			got := pf[0]
			if got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}
