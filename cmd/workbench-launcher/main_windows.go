//go:build windows

package main

//go:generate go run gen_syso.go syso.go

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	mbOK                  = 0x00000000
	mbIconError           = 0x00000010
	createNoWindow        = 0x08000000
	createNewProcessGroup = 0x00000200
)

var (
	user32      = syscall.NewLazyDLL("user32.dll")
	messageBoxW = user32.NewProc("MessageBoxW")
)

func showErrorDialog(title, message string) {
	t, err1 := syscall.UTF16PtrFromString(title)
	m, err2 := syscall.UTF16PtrFromString(message)
	if err1 != nil || err2 != nil {
		return
	}
	_, _, _ = messageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(t)),
		uintptr(mbOK|mbIconError),
	)
}

func main() {
	exePath, err := os.Executable()
	if err != nil {
		showErrorDialog("Hirdforge Workbench", fmt.Sprintf("Failed to locate launcher executable:\n\n%v", err))
		os.Exit(1)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && resolved != "" {
		exePath = resolved
	}

	appDir, electronPath, workDir := resolveWindowsPaths(exePath)

	info, err := os.Stat(electronPath)
	if err != nil || info.IsDir() {
		showErrorDialog("Hirdforge Workbench", missingElectronMessage(electronPath))
		os.Exit(1)
	}

	args := buildElectronArgs(appDir, os.Args[1:])
	cmd := exec.Command(electronPath, args...)
	cmd.Dir = workDir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNoWindow | createNewProcessGroup,
	}

	if err := launchWithSplash(cmd); err != nil {
		showErrorDialog(
			"Hirdforge Workbench",
			fmt.Sprintf("Failed to launch Hirdforge Workbench:\n\n%v", err),
		)
		os.Exit(1)
	}
}
