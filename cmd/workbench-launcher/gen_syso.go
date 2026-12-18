//go:build ignore

// Generates resource_windows_amd64.syso and resource_windows_arm64.syso from
// desktop/assets/icon.ico so `go build ./cmd/workbench-launcher` embeds the
// Hirdforge brand icon directly into Hirdforge Workbench.exe with zero
// external tools.
//
// Run from cmd/workbench-launcher:
//
//	go generate .
package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	icoPath := filepath.Join("..", "..", "desktop", "assets", "icon.ico")
	ico, err := os.ReadFile(icoPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", icoPath, err)
		os.Exit(1)
	}
	targets := []struct {
		file    string
		machine uint16
		reloc   uint16
	}{
		{"resource_windows_amd64.syso", 0x8664, 0x0003},
		{"resource_windows_arm64.syso", 0xAA64, 0x0002},
	}
	for _, t := range targets {
		data, err := buildIconSYSO(ico, t.machine, t.reloc)
		if err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n", t.file, err)
			os.Exit(1)
		}
		if err := os.WriteFile(t.file, data, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write %s: %v\n", t.file, err)
			os.Exit(1)
		}
		fmt.Printf("wrote %s (%d bytes)\n", t.file, len(data))
	}
}
