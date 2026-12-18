//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "workbench-launcher is a Windows GUI launcher; on Unix use desktop/launch.js")
	os.Exit(1)
}
