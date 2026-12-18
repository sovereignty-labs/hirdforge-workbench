package tools

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Chromium's own sandbox.
//
// The browser the agent drives renders pages the agent chose — including
// whatever a web page it visits serves. Chromium's sandbox is what stands
// between a renderer exploit and the user the server runs as. It was
// switched off unconditionally (--no-sandbox), because on many hosts it
// cannot start: a container without user namespaces, or a distribution that
// restricts unprivileged user namespaces for binaries without a profile
// (Ubuntu 24.04 with a downloaded Chromium), where Chromium aborts at launch.
//
// So the sandbox is used wherever it works, decided by trying it once per
// binary. Where it does not work the browser still runs, without it, and
// that fact is reported once rather than assumed for everyone.

// EnvChromeSandbox overrides the probe: "on" always uses the sandbox (a
// launch failure is then the operator's to see), "off" never does.
const EnvChromeSandbox = "HIRDFORGE_WORKBENCH_CHROME_SANDBOX"

// ChromeSandbox is the outcome for one Chromium binary.
type ChromeSandbox struct {
	// Usable: launch Chromium with its sandbox.
	Usable bool
	// Reason says why not, or how the answer was reached.
	Reason string
}

var chromeSandboxProbes sync.Map // chrome path -> *chromeSandboxProbe

type chromeSandboxProbe struct {
	once   sync.Once
	result ChromeSandbox
}

// ProbeChromeSandbox reports whether chromePath can run with its sandbox.
// The answer is computed once per path per process; first is true on the
// call that computed it, so a caller can report it exactly once.
func ProbeChromeSandbox(chromePath string) (result ChromeSandbox, first bool) {
	v, _ := chromeSandboxProbes.LoadOrStore(chromePath, &chromeSandboxProbe{})
	p := v.(*chromeSandboxProbe)
	p.once.Do(func() {
		first = true
		p.result = probeChromeSandbox(chromePath)
	})
	return p.result, first
}

func probeChromeSandbox(chromePath string) ChromeSandbox {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvChromeSandbox))) {
	case "on", "1", "true":
		return ChromeSandbox{Usable: true, Reason: EnvChromeSandbox + " forces the sandbox on"}
	case "off", "0", "false":
		return ChromeSandbox{Usable: false, Reason: EnvChromeSandbox + " turns the sandbox off"}
	}
	if chromePath == "" {
		return ChromeSandbox{Usable: false, Reason: "no Chromium binary"}
	}
	dir, err := os.MkdirTemp("", "workbench-chrome-probe-")
	if err != nil {
		return ChromeSandbox{Usable: false, Reason: "probe could not create a profile dir: " + err.Error()}
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chromePath,
		"--headless=new", "--disable-gpu", "--disable-dev-shm-usage",
		"--user-data-dir="+dir, "--dump-dom", "about:blank")
	cmd.Env = ChildEnv()
	// Chromium aborts when its sandbox cannot start; if the host writes core
	// files to the working directory, that is the profile dir removed above.
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ChromeSandbox{Usable: true, Reason: "Chromium started with its sandbox"}
	}
	reason := "Chromium does not start with its sandbox on this host (" + err.Error() + ")"
	if hint := sandboxFailureHint(string(out)); hint != "" {
		reason += ": " + hint
	}
	return ChromeSandbox{Usable: false, Reason: reason}
}

// sandboxFailureHint picks the line of Chromium's output that names the
// sandbox problem, when there is one.
func sandboxFailureHint(out string) string {
	for _, line := range strings.Split(out, "\n") {
		l := strings.ToLower(line)
		if strings.Contains(l, "sandbox") || strings.Contains(l, "namespace") {
			line = strings.TrimSpace(line)
			if len(line) > 200 {
				line = line[:200]
			}
			return line
		}
	}
	return ""
}
