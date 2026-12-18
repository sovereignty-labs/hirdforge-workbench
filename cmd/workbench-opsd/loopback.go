//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
)

func loopbackAddr(a string) (string, error) {
	h, _, err := net.SplitHostPort(a)
	if err != nil {
		return "", fmt.Errorf("web_listen tcp address: %w", err)
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return "", errors.New("web_listen tcp address must be a loopback IP (never LAN-reachable)")
	}
	return a, nil
}

// isLoopbackAddr reports whether the host:port string's host is a loopback IP.
func isLoopbackAddr(a string) bool {
	h, _, err := net.SplitHostPort(a)
	if err != nil {
		return false
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
