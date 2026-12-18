// H1-C — Pre-PR verification hook: a repository may declare shell steps in
// <worktree>/.workbench/verify.yaml that must pass before open-pull-request
// pushes the branch. A missing config is a no-op (zero overhead, fully
// backwards-compatible); a failing step blocks the push with the step name,
// its exit status or timeout, and the tail of its output so the agent can fix
// the problem and retry.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
	yaml "gopkg.in/yaml.v3"
)

const (
	prePRVerifyRelPath        = ".workbench/verify.yaml"
	prePRVerifyDefaultTimeout = 120 * time.Second
	prePRVerifyMinTimeout     = 1 * time.Second
	prePRVerifyMaxTimeout     = 300 * time.Second
	prePRVerifyOutputTail     = 2 * 1024
)

// verifyConfig is the parsed .workbench/verify.yaml shape:
//
//	steps:
//	  - name: typecheck
//	    cmd: cd web && npx tsc --noEmit
//	    timeout_sec: 120
type verifyConfig struct {
	Steps []verifyStep `yaml:"steps"`
}

type verifyStep struct {
	Name       string `yaml:"name"`
	Cmd        string `yaml:"cmd"`
	TimeoutSec int    `yaml:"timeout_sec"`
}

// loadPrePRVerify reads <worktreePath>/.workbench/verify.yaml. A missing file
// returns (nil, nil): projects without the hook pay nothing. Malformed YAML,
// an unknown top-level key, a non-list steps, or a step with an empty name or
// cmd is a clear error — a broken hook must block, never silently pass.
func loadPrePRVerify(worktreePath string) (*verifyConfig, error) {
	raw, err := os.ReadFile(filepath.Join(worktreePath, prePRVerifyRelPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, errInternal("reading " + prePRVerifyRelPath + ": " + err.Error())
	}
	var cfg verifyConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			// An empty document parses as no steps: nothing to verify.
			return &verifyConfig{}, nil
		}
		return nil, errInvalid("parsing " + prePRVerifyRelPath + ": " + err.Error())
	}
	for i := range cfg.Steps {
		cfg.Steps[i].Name = strings.TrimSpace(cfg.Steps[i].Name)
		cfg.Steps[i].Cmd = strings.TrimSpace(cfg.Steps[i].Cmd)
		if cfg.Steps[i].Name == "" {
			return nil, errInvalid(prePRVerifyRelPath + ": steps[" + fmt.Sprint(i) + "] has an empty name")
		}
		if cfg.Steps[i].Cmd == "" {
			return nil, errInvalid(prePRVerifyRelPath + ": step " + cfg.Steps[i].Name + " has an empty cmd")
		}
	}
	return &cfg, nil
}

// runPrePRVerify executes the repository's .workbench/verify.yaml steps
// sequentially in worktreePath. No config file: nil (pass). Each step runs
// under `sh -c` with a per-step timeout (default 120s, clamped to 1..300s)
// and the server's child environment minus server secrets and any
// HIRDFORGE_WORKBENCH_TLS_* paths. The first failing step (non-zero exit or
// timeout) aborts the rest and returns a 409 carrying the step name, the
// outcome, and the last ~2KB of combined output.
func runPrePRVerify(ctx context.Context, worktreePath string) error {
	cfg, err := loadPrePRVerify(worktreePath)
	if err != nil {
		return err
	}
	if cfg == nil || len(cfg.Steps) == 0 {
		return nil
	}
	env := cleanPrePRVerifyEnv()
	for i := range cfg.Steps {
		step := cfg.Steps[i]
		timeout := prePRVerifyDefaultTimeout
		if step.TimeoutSec > 0 {
			timeout = time.Duration(step.TimeoutSec) * time.Second
		}
		if timeout < prePRVerifyMinTimeout {
			timeout = prePRVerifyMinTimeout
		}
		if timeout > prePRVerifyMaxTimeout {
			timeout = prePRVerifyMaxTimeout
		}
		stepCtx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(stepCtx, "sh", "-c", step.Cmd)
		cmd.Dir = worktreePath
		cmd.Env = env
		cmd.WaitDelay = 500 * time.Millisecond
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		runErr := cmd.Run()
		cancel()
		if runErr == nil {
			continue
		}
		tail := outputTail(buf.String(), prePRVerifyOutputTail)
		detail := "pre-PR verification step " + step.Name + " failed"
		switch {
		case stepCtx.Err() != nil && errors.Is(stepCtx.Err(), context.DeadlineExceeded):
			detail += fmt.Sprintf(" (timed out after %s)", timeout)
		default:
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				detail += fmt.Sprintf(" (exit code %d)", ee.ExitCode())
			} else {
				detail += " (" + runErr.Error() + ")"
			}
		}
		if tail != "" {
			detail += ":\n" + tail
		}
		return errConflict(detail + "\n\nFix the issue and call open-pull-request again.")
	}
	return nil
}

// cleanPrePRVerifyEnv is the allowlisted child environment: server credentials
// are dropped by tools.ChildEnv, and any HIRDFORGE_WORKBENCH_TLS_* variables
// (materialized TLS paths for another Workbench feature) are filtered out so a
// verification step cannot read them.
func cleanPrePRVerifyEnv() []string {
	base := tools.ChildEnv()
	out := make([]string, 0, len(base))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(name), "HIRDFORGE_WORKBENCH_TLS_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// outputTail keeps the last n bytes of s on a line boundary when possible.
func outputTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	t := s[len(s)-n:]
	if idx := strings.IndexByte(t, '\n'); idx >= 0 && idx < len(t)-1 {
		t = t[idx+1:]
	}
	return strings.TrimSpace(t)
}
