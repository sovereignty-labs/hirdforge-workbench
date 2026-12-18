// The --open / HIRDFORGE_WORKBENCH_OPEN helper: once the HTTP/HTTPS listener
// is bound, launch the operator's default browser at the local URL. Zero
// dependencies — one exec per platform, and only for http/https URLs (a
// file:// or javascript: URL must never reach the OS launcher).
package main

import (
	"fmt"
	"net"
	"net/url"
	"os/exec"
)

// openBrowserCommand returns the executable and argv that open rawURL in the
// default browser on the given GOOS. It refuses anything but a parseable
// http/https URL: the URL reaches a shell-adjacent OS launcher (rundll32,
// open, xdg-open), so a file://, javascript:, or otherwise exotic scheme is
// a hard error, not a best-effort attempt.
func openBrowserCommand(goos, rawURL string) (bin string, args []string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", nil, fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", nil, fmt.Errorf("refusing to open %q in a browser: only http/https URLs with a host are allowed", rawURL)
	}
	switch goos {
	case "windows":
		// rundll32's URL moniker handler is the dependency-free default.
		return "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}, nil
	case "darwin":
		return "open", []string{rawURL}, nil
	case "linux":
		return "xdg-open", []string{rawURL}, nil
	default:
		return "", nil, fmt.Errorf("no browser launcher for platform %q", goos)
	}
}

// browserURL builds the URL --open should launch for a listen address. The
// scheme follows TLS; a wildcard bind ("" or 0.0.0.0) becomes 127.0.0.1 so
// the browser always lands on the local machine.
func browserURL(addr string, tls bool) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	scheme := "http"
	if tls {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port), nil
}

// openBrowserAsync launches the default browser at rawURL without blocking
// the server: the child is started and reaped in the background, and any
// launch failure (no desktop session, missing xdg-open) is returned to the
// caller for a log line, never a server exit.
func openBrowserAsync(rawURL, goos string) error {
	bin, args, err := openBrowserCommand(goos, rawURL)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("launching %s: %w", bin, err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// envOpenRequested reports whether HIRDFORGE_WORKBENCH_OPEN asks for --open.
// Only "1" and "true" (case-insensitive) count; "0"/"false"/unset do not.
func envOpenRequested(value string) bool {
	switch value {
	case "1", "true", "TRUE", "True":
		return true
	}
	return false
}
