package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
)

// runHarnessExec is `workbench-server harness-exec --policy FILE -- cmd args`.
// It reads the policy, deletes the file, applies Landlock, and execs the
// harness. The policy is not left in the environment. A failure here is a
// failed start: the helper never execs an unsandboxed harness.
func runHarnessExec(args []string) error {
	path, argv, err := parseHarnessExec(args)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	_ = os.Remove(path)
	if err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	var pol sandbox.Policy
	if err := json.Unmarshal(data, &pol); err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	if err := sandbox.Apply(pol); err != nil {
		return err
	}
	return syscall.Exec(argv[0], argv, os.Environ())
}

func parseHarnessExec(args []string) (string, []string, error) {
	if len(args) < 4 || args[0] != "--policy" || args[2] != "--" {
		return "", nil, fmt.Errorf("usage: workbench-server harness-exec --policy FILE -- cmd [args...]")
	}
	argv := args[3:]
	if strings.TrimSpace(argv[0]) == "" {
		return "", nil, fmt.Errorf("harness-exec: missing command")
	}
	return args[1], argv, nil
}
