// Package main implements the zero-console Windows GUI launcher
// ("Hirdforge Workbench.exe") that locates the bundled Electron runtime next
// to itself and launches the desktop app without flashing a console window.
package main

import (
	"fmt"
	"strings"
	"time"
)

const (
	splashLogicalWidth   = 460
	splashLogicalHeight  = 220
	splashTitleText      = "Starting Hirdforge Workbench..."
	splashSubtitleInit   = "Starting desktop runtime..."
	splashSubtitleSlow   = "Still starting... (first launch can take a moment)"
	splashSlowThreshold  = 5 * time.Second
	splashExitGrace      = 1500 * time.Millisecond
	splashMaxWait        = 90 * time.Second
	splashPollIntervalMs = 250
	workbenchTitlePrefix = "hirdforge workbench"
)

// resolveWindowsPaths derives the Electron executable path, the app directory
// argument passed to Electron, and the working directory from the launcher's
// own executable path.
//
// Any trailing path separator is stripped so Windows CommandLineToArgvW never
// sees an escaped trailing quote (`\"`), and drive roots (`C:\`) normalize to
// `C:\.` for appDir while keeping `C:\electron\electron.exe` free of doubled
// separators and `C:\` as the working directory.
func resolveWindowsPaths(exePath string) (appDir, electronPath, workDir string) {
	normalized := strings.ReplaceAll(exePath, "/", `\`)
	idx := strings.LastIndexByte(normalized, '\\')
	var dir string
	if idx < 0 {
		dir = "."
	} else if idx == 0 {
		dir = `\`
	} else {
		dir = normalized[:idx]
	}

	trimmed := strings.TrimRight(dir, `\`)
	switch {
	case trimmed == "":
		// Root path without drive letter (e.g. `\Hirdforge Workbench.exe`).
		return `\.`, `\electron\electron.exe`, `\`
	case len(trimmed) == 2 && trimmed[1] == ':':
		// Windows drive root (e.g. `C:\Hirdforge Workbench.exe`).
		return trimmed + `\.`, trimmed + `\electron\electron.exe`, trimmed + `\`
	default:
		return trimmed, trimmed + `\electron\electron.exe`, trimmed
	}
}

// buildElectronArgs returns the argv slice passed to electron.exe: the app
// directory first, followed by any arguments forwarded to the launcher
// (for example deep-link URLs).
func buildElectronArgs(appDir string, forwarded []string) []string {
	args := make([]string, 0, 1+len(forwarded))
	args = append(args, appDir)
	args = append(args, forwarded...)
	return args
}

// missingElectronMessage formats the native Windows dialog error shown when
// electron\electron.exe is not found beside the launcher.
func missingElectronMessage(electronPath string) string {
	return fmt.Sprintf(
		"Could not find the Hirdforge Workbench desktop runtime:\n\n%s\n\nPlease reinstall Hirdforge Workbench or ensure the electron folder sits beside Hirdforge Workbench.exe.",
		electronPath,
	)
}

// rgbToColorRef packs 8-bit RGB channels into a Win32 COLORREF (0x00BBGGRR).
func rgbToColorRef(r, g, b uint8) uint32 {
	return uint32(r) | uint32(g)<<8 | uint32(b)<<16
}

// splashSubtitleForElapsed selects the splash subtitle for the elapsed wait time.
func splashSubtitleForElapsed(d time.Duration) string {
	if d >= splashSlowThreshold {
		return splashSubtitleSlow
	}
	return splashSubtitleInit
}

// isWorkbenchWindowTitle reports whether title matches a Hirdforge Workbench
// top-level window (case-insensitive prefix).
func isWorkbenchWindowTitle(title string) bool {
	trimmed := strings.TrimSpace(title)
	if len(trimmed) < len(workbenchTitlePrefix) {
		return false
	}
	return strings.EqualFold(trimmed[:len(workbenchTitlePrefix)], workbenchTitlePrefix)
}
