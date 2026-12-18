//go:build !linux

// workbench-opsd is Linux-only (SO_PEERCRED, cgroup v2 delegation, POSIX
// process hardening). On every other platform the package compiles to this
// stub so cross-platform builds (`GOOS=windows go build ./...`) stay green:
// running the binary prints the platform error and exits 1.
package main

import (
	"fmt"
	"net"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "workbench-opsd is only supported on Linux")
	os.Exit(1)
}

// isLoopbackAddr reports whether the host:port string's host is a loopback IP
// (shared validation, used by config on every platform).
func isLoopbackAddr(a string) bool {
	h, _, err := net.SplitHostPort(a)
	if err != nil {
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
