//go:build unix

package mcp

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Close takes down what the server started, and returns.
func TestStdioClientCloseKillsTheServersChildren(t *testing.T) {
	exe := buildStdioMCPServer(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("WB_PID_FILE", pidFile)
	c, err := NewStdioClient(exe+" orphan", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 {
		if raw, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake launcher never started its child")
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	_ = c.Close()
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("Close took %s with a child holding the pipes", took)
	}
	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the server's child (pid %d) survived Close", pid)
	}
}
