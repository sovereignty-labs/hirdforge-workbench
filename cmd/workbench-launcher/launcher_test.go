package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveWindowsPaths(t *testing.T) {
	cases := []struct {
		name         string
		exePath      string
		wantAppDir   string
		wantElectron string
		wantWorkDir  string
	}{
		{
			name:         "per-user MSI install dir",
			exePath:      `C:\Users\Alice\AppData\Local\Hirdforge\Workbench\Hirdforge Workbench.exe`,
			wantAppDir:   `C:\Users\Alice\AppData\Local\Hirdforge\Workbench`,
			wantElectron: `C:\Users\Alice\AppData\Local\Hirdforge\Workbench\electron\electron.exe`,
			wantWorkDir:  `C:\Users\Alice\AppData\Local\Hirdforge\Workbench`,
		},
		{
			name:         "spaces and exclamation mark",
			exePath:      `C:\Program Files\Workbench!\Hirdforge Workbench.exe`,
			wantAppDir:   `C:\Program Files\Workbench!`,
			wantElectron: `C:\Program Files\Workbench!\electron\electron.exe`,
			wantWorkDir:  `C:\Program Files\Workbench!`,
		},
		{
			name:         "drive root C:\\ normalizes appDir to C:\\.",
			exePath:      `C:\Hirdforge Workbench.exe`,
			wantAppDir:   `C:\.`,
			wantElectron: `C:\electron\electron.exe`,
			wantWorkDir:  `C:\`,
		},
		{
			name:         "drive root with redundant slashes",
			exePath:      `D:\\\Hirdforge Workbench.exe`,
			wantAppDir:   `D:\.`,
			wantElectron: `D:\electron\electron.exe`,
			wantWorkDir:  `D:\`,
		},
		{
			name:         "forward slashes normalized",
			exePath:      `C:/Portable/Workbench/Hirdforge Workbench.exe`,
			wantAppDir:   `C:\Portable\Workbench`,
			wantElectron: `C:\Portable\Workbench\electron\electron.exe`,
			wantWorkDir:  `C:\Portable\Workbench`,
		},
		{
			name:         "UNC subdirectory",
			exePath:      `\\fileserver\share\Workbench\Hirdforge Workbench.exe`,
			wantAppDir:   `\\fileserver\share\Workbench`,
			wantElectron: `\\fileserver\share\Workbench\electron\electron.exe`,
			wantWorkDir:  `\\fileserver\share\Workbench`,
		},
		{
			name:         "UNC share root",
			exePath:      `\\fileserver\share\Hirdforge Workbench.exe`,
			wantAppDir:   `\\fileserver\share`,
			wantElectron: `\\fileserver\share\electron\electron.exe`,
			wantWorkDir:  `\\fileserver\share`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appDir, electronPath, workDir := resolveWindowsPaths(tc.exePath)
			if appDir != tc.wantAppDir {
				t.Errorf("appDir = %q, want %q", appDir, tc.wantAppDir)
			}
			if electronPath != tc.wantElectron {
				t.Errorf("electronPath = %q, want %q", electronPath, tc.wantElectron)
			}
			if workDir != tc.wantWorkDir {
				t.Errorf("workDir = %q, want %q", workDir, tc.wantWorkDir)
			}
			if strings.HasSuffix(appDir, `\`) {
				t.Errorf("appDir %q must not end with trailing backslash", appDir)
			}
			if strings.HasSuffix(appDir, `:`) {
				t.Errorf("appDir %q must not be drive-relative", appDir)
			}
			// Never produce doubled backslash inside electronPath (ignoring leading \\ of UNC paths).
			check := strings.TrimPrefix(electronPath, `\\`)
			if strings.Contains(check, `\\`) {
				t.Errorf("electronPath %q contains doubled backslash", electronPath)
			}
		})
	}
}

func TestBuildElectronArgs(t *testing.T) {
	forwarded := []string{"hirdforge-workbench://thread/th_123", "--flag"}
	args := buildElectronArgs(`C:\Workbench`, forwarded)
	want := []string{`C:\Workbench`, "hirdforge-workbench://thread/th_123", "--flag"}
	if len(args) != len(want) {
		t.Fatalf("len(args) = %d, want %d", len(args), len(want))
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, args[i], want[i])
		}
	}
	// Mutating returned slice must not mutate caller slice.
	args[1] = "mutated"
	if forwarded[0] != "hirdforge-workbench://thread/th_123" {
		t.Errorf("caller slice was mutated: %v", forwarded)
	}
}

func TestMissingElectronMessage(t *testing.T) {
	p := `C:\Users\Alice\AppData\Local\Hirdforge\Workbench\electron\electron.exe`
	msg := missingElectronMessage(p)
	if !strings.Contains(msg, p) {
		t.Errorf("message missing electron path %q: %s", p, msg)
	}
	if !strings.Contains(msg, "Hirdforge Workbench") {
		t.Errorf("message missing product name: %s", msg)
	}
}

func TestRgbToColorRef(t *testing.T) {
	cases := []struct {
		name    string
		r, g, b uint8
		want    uint32
	}{
		{name: "Forge-at-Night background #141D20", r: 0x14, g: 0x1D, b: 0x20, want: 0x00201D14},
		{name: "border #273A3B", r: 0x27, g: 0x3A, b: 0x3B, want: 0x003B3A27},
		{name: "diamond teal #31E0A3", r: 0x31, g: 0xE0, b: 0xA3, want: 0x00A3E031},
		{name: "title text #E6EFEF", r: 0xE6, g: 0xEF, b: 0xEF, want: 0x00EFEFE6},
		{name: "subtitle text #8CA1A6", r: 0x8C, g: 0xA1, b: 0xA6, want: 0x00A6A18C},
		{name: "pure red #FF0000", r: 0xFF, g: 0x00, b: 0x00, want: 0x000000FF},
		{name: "pure blue #0000FF", r: 0x00, g: 0x00, b: 0xFF, want: 0x00FF0000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rgbToColorRef(tc.r, tc.g, tc.b); got != tc.want {
				t.Errorf("rgbToColorRef(0x%02X, 0x%02X, 0x%02X) = 0x%08X, want 0x%08X", tc.r, tc.g, tc.b, got, tc.want)
			}
		})
	}
}

func TestSplashSubtitleForElapsed(t *testing.T) {
	if got := splashSubtitleForElapsed(0); got != "Starting desktop runtime..." {
		t.Errorf("0s subtitle = %q", got)
	}
	if got := splashSubtitleForElapsed(4999 * time.Millisecond); got != "Starting desktop runtime..." {
		t.Errorf("4.999s subtitle = %q", got)
	}
	if got := splashSubtitleForElapsed(5 * time.Second); got != "Still starting... (first launch can take a moment)" {
		t.Errorf("5s subtitle = %q", got)
	}
	if got := splashSubtitleForElapsed(45 * time.Second); got != "Still starting... (first launch can take a moment)" {
		t.Errorf("45s subtitle = %q", got)
	}
}

func TestIsWorkbenchWindowTitle(t *testing.T) {
	cases := []struct {
		title string
		want  bool
	}{
		{"Hirdforge Workbench", true},
		{"Hirdforge Workbench — Startup Error", true},
		{"hirdforge workbench", true},
		{"  HIRDFORGE WORKBENCH - Local  ", true},
		{"Starting Hirdforge Workbench...", false},
		{"Electron", false},
		{"Hirdforge", false},
		{"", false},
		{"   ", false},
	}
	for _, tc := range cases {
		if got := isWorkbenchWindowTitle(tc.title); got != tc.want {
			t.Errorf("isWorkbenchWindowTitle(%q) = %v, want %v", tc.title, got, tc.want)
		}
	}
}

func TestCommittedSYSOsMatchDesktopICO(t *testing.T) {
	icoPath := filepath.Join("..", "..", "desktop", "assets", "icon.ico")
	ico, err := os.ReadFile(icoPath)
	if err != nil {
		t.Fatalf("read %s: %v", icoPath, err)
	}
	frames, err := parseICO(ico)
	if err != nil {
		t.Fatalf("parseICO: %v", err)
	}
	if len(frames) != 4 {
		t.Fatalf("expected 4 icon frames (32/64/128/256), got %d", len(frames))
	}
	pngMagic := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	for i, f := range frames {
		if !bytes.HasPrefix(f.data, pngMagic) {
			t.Errorf("ico frame %d does not start with PNG magic", i)
		}
	}

	targets := []struct {
		file    string
		machine uint16
		reloc   uint16
	}{
		{"resource_windows_amd64.syso", coffMachineAMD64, relAMD64Addr32NB},
		{"resource_windows_arm64.syso", coffMachineARM64, relARM64Addr32NB},
	}
	for _, tc := range targets {
		want, err := buildIconSYSO(ico, tc.machine, tc.reloc)
		if err != nil {
			t.Fatalf("buildIconSYSO(%s): %v", tc.file, err)
		}
		got, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is out of sync with desktop/assets/icon.ico — run `go generate ./cmd/workbench-launcher`", tc.file)
		}
		// Sanity-check COFF header fields.
		if gotMachine := binary.LittleEndian.Uint16(got[0:2]); gotMachine != tc.machine {
			t.Errorf("%s machine = 0x%x, want 0x%x", tc.file, gotMachine, tc.machine)
		}
		if secs := binary.LittleEndian.Uint16(got[2:4]); secs != 1 {
			t.Errorf("%s sections = %d, want 1", tc.file, secs)
		}
		if string(got[20:25]) != ".rsrc" {
			t.Errorf("%s section name = %q, want .rsrc", tc.file, string(got[20:25]))
		}
	}
}
