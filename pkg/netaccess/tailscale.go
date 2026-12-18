// Package netaccess provides Tailscale auto-discovery helpers for the
// Workbench mobile pairing flow. It is intentionally dependency-free:
// only the Go standard library, no go.mod changes.
package netaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Runner executes a command (looked up by name in PATH) with the given
// arguments and returns its stdout bytes. It is injectable for unit tests.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// defaultRunner runs the command via os/exec, honoring ctx cancellation.
func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// statusTimeout bounds each tailscale CLI invocation so probing never hangs.
const statusTimeout = 3 * time.Second

// TailscaleStatus is the result of probing the local tailscaled/tailscale
// installation. It degrades gracefully to zero values when Tailscale is not
// installed so callers can still surface a helpful SetupCommand hint.
type TailscaleStatus struct {
	// Installed reports whether the `tailscale` CLI was found in PATH.
	Installed bool `json:"installed"`
	// Running reports whether BackendState is "Running".
	Running bool `json:"running"`
	// BackendState is the raw tailscaled backend state (e.g. "Running",
	// "Stopped", "NeedsLogin"). Empty when unavailable.
	BackendState string `json:"backendState,omitempty"`
	// DNSName is the MagicDNS name with the trailing dot trimmed,
	// e.g. "mybox.tailnet.ts.net". Empty when MagicDNS is off.
	DNSName string `json:"dnsName,omitempty"`
	// IPs holds the tailscale IPv4/IPv6 addresses of this node.
	IPs []string `json:"ips,omitempty"`
	// MagicDNSSuffix is the tailnet DNS suffix, e.g. "tailnet.ts.net".
	MagicDNSSuffix string `json:"magicDNSSuffix,omitempty"`
	// ServeActive reports whether `tailscale serve` is already proxying
	// the requested local port for HTTPS.
	ServeActive bool `json:"serveActive"`
	// HTTPSURL is "https://<DNSName>" when Ready, else empty.
	HTTPSURL string `json:"httpsUrl,omitempty"`
	// Ready reports whether an HTTPS URL can be derived (installed,
	// running, and MagicDNS name present).
	Ready bool `json:"ready"`
	// SetupCommand is the copy-paste command that enables background
	// HTTPS serving for localPort via tailscale serve.
	SetupCommand string `json:"setupCommand"`
	// Hint is a human-readable note when the probe could not complete
	// (binary missing, stopped daemon, malformed output, ...).
	Hint string `json:"hint,omitempty"`

	// lookup resolves the tailscale binary path; nil means exec.LookPath.
	// Set by tests to simulate a missing or present CLI.
	lookup func(string) (string, error)
}

// statusJSON mirrors the subset of `tailscale status --json` we consume.
type statusJSON struct {
	BackendState   string `json:"BackendState"`
	Self           selfJSON
	MagicDNSSuffix string `json:"MagicDNSSuffix"`
}

type selfJSON struct {
	DNSName      string   `json:"DNSName"`
	TailscaleIPs []string `json:"TailscaleIPs"`
}

// serveStatusJSON mirrors the subset of `tailscale serve status --json`
// we consume. The real schema nests handler info under a map keyed by
// port/proto, so we walk it generically.
type serveStatusJSON struct {
	Handler map[string]json.RawMessage `json:"Handler,omitempty"`
	TCP     map[string]json.RawMessage `json:"TCP,omitempty"`
	HTTPS   map[string]json.RawMessage `json:"HTTPS,omitempty"`
}

// ProbeTailscale detects the local Tailscale installation and reports
// whether an HTTPS URL can be derived for localPort. It never hangs: each
// CLI invocation is bounded by a 3 second timeout via context. Use
// ProbeTailscaleWith to inject a custom Runner (unit tests pass a mock).
func ProbeTailscale(ctx context.Context, localPort int) TailscaleStatus {
	return ProbeTailscaleWith(ctx, localPort, defaultRunner)
}

// ProbeTailscaleWith is ProbeTailscale with an injectable Runner.
func ProbeTailscaleWith(ctx context.Context, localPort int, run Runner) TailscaleStatus {
	return probeWith(ctx, localPort, run, nil)
}

// ProbeTailscaleWithLookup is ProbeTailscaleWith with an injectable binary
// lookup (tests use it to simulate the CLI being present).
func ProbeTailscaleWithLookup(ctx context.Context, localPort int, run Runner, lookup func(string) (string, error)) TailscaleStatus {
	return probeWith(ctx, localPort, run, lookup)
}

// probeWith is the shared implementation. lookup may be nil (defaults to
// exec.LookPath); tests inject a stub to simulate installed/missing CLI.
func probeWith(ctx context.Context, localPort int, run Runner, lookup func(string) (string, error)) TailscaleStatus {
	st := TailscaleStatus{
		SetupCommand: fmt.Sprintf("tailscale serve --bg http://127.0.0.1:%d", localPort),
		lookup:       lookup,
	}

	lookup2 := st.lookup
	if lookup2 == nil {
		lookup2 = exec.LookPath
	}
	if _, err := lookup2("tailscale"); err != nil {
		st.Hint = "tailscale CLI not found in PATH; install Tailscale and re-run, or use a plain-LAN pairing URL"
		return st
	}
	st.Installed = true

	runCtx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()

	out, err := run(runCtx, "tailscale", "status", "--json")
	if err != nil {
		st.Hint = fmt.Sprintf("tailscale status failed: %v", err)
		return st
	}

	var sj statusJSON
	if err := json.Unmarshal(out, &sj); err != nil {
		st.Hint = fmt.Sprintf("could not parse tailscale status output: %v", err)
		return st
	}

	st.BackendState = sj.BackendState
	st.MagicDNSSuffix = sj.MagicDNSSuffix
	st.DNSName = strings.TrimSuffix(sj.Self.DNSName, ".")
	st.IPs = append(st.IPs, sj.Self.TailscaleIPs...)
	st.Running = sj.BackendState == "Running"

	if !st.Running {
		st.Hint = fmt.Sprintf("tailscale backend is %q; start it with `tailscale up`", orUnknown(sj.BackendState))
		return st
	}
	if st.DNSName == "" {
		st.Hint = "tailscale is running but MagicDNS is off; enable MagicDNS for an HTTPS URL"
		return st
	}

	// Best-effort: is HTTPS already proxied to localPort?
	if serveJSON, err := run(runCtx, "tailscale", "serve", "status", "--json"); err == nil {
		st.ServeActive = serveCoversPort(serveJSON, localPort)
	}

	st.HTTPSURL = "https://" + st.DNSName
	st.Ready = true
	return st
}

// serveCoversPort reports whether the `tailscale serve status --json`
// payload indicates a handler already proxying localPort. It scans every
// Handler/TCP/HTTPS section for the upstream port, matching forms like
// {"Handler":{"443":{"Proxy":"http://127.0.0.1:8443"}}} as well as
// {"TCP":{"8443":...}}. A match requires the port digits to appear in the
// section payload as the port of a URL, path, or key.
func serveCoversPort(out []byte, localPort int) bool {
	var sv serveStatusJSON
	if err := json.Unmarshal(out, &sv); err != nil {
		return false
	}
	port := fmt.Sprintf("%d", localPort)
	for _, section := range []map[string]json.RawMessage{sv.TCP, sv.Handler, sv.HTTPS} {
		for _, raw := range section {
			// Match the port as a discrete token: ":8443", "/8443",
			// or the whole key/value. Avoids false hits on unrelated
			// numbers that merely contain the digits.
			for _, needle := range []string{":" + port, "/" + port} {
				if strings.Contains(string(raw), needle) {
					return true
				}
			}
			var node struct {
				Proxy string `json:"Proxy"`
			}
			if json.Unmarshal(raw, &node) == nil && strings.HasSuffix(node.Proxy, port) {
				return true
			}
		}
	}
	return false
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
