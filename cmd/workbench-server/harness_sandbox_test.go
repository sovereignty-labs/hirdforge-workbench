package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
)

func TestPluginStandardRunsWhenSandboxed(t *testing.T) {
	if !sandbox.Available() {
		t.Skipf("landlock ABI %d cannot restrict TCP connect", sandbox.ABI())
	}
	h := newHarnessTestServer(t)
	if !h.srv.sandboxReady {
		t.Fatal("server did not notice Landlock")
	}
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses")
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	for _, info := range list {
		id := str(info, "id")
		switch id {
		case harness.NativeID:
			if str(info, "sandbox") != "" {
				t.Fatalf("native sandbox = %v", info)
			}
		default:
			if str(info, "sandbox") != harness.SandboxActive {
				t.Fatalf("%s sandbox = %v", id, info)
			}
		}
	}
	repo := newCommittedRepo(t)
	pid := str(h.openProject(repo, nil), "id")
	th := h.createThread(pid, map[string]any{"title": "sandboxed", "harness_id": "fake"})
	tid := str(th, "id")
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"access_mode": "standard"})
	if code != http.StatusOK || str(body, "access_mode") != "standard" {
		t.Fatalf("standard with the sandbox: %d %v", code, body)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("post: %d %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))
	code, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	turns := view["turns"].([]any)
	if len(turns) != 1 || str(turns[0].(map[string]any), "access_mode") != "standard" || str(turns[0].(map[string]any), "state") != "finished" {
		t.Fatalf("turn = %v", turns)
	}
}

func TestHarnessExecCannotReadCredentials(t *testing.T) {
	if !sandbox.Available() {
		t.Skipf("landlock ABI %d cannot restrict TCP connect", sandbox.ABI())
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	secret := filepath.Join(base, "home", ".git-credentials")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(secret), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "ok.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("user:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol, err := sandbox.Build(sandbox.Request{
		Workdir:  work,
		StateDir: filepath.Join(base, "state"),
		TempDir:  filepath.Join(base, "tmp"),
		Home:     filepath.Join(base, "home"),
		Binaries: []string{"/bin/cat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(base, "policy.json")
	if err := os.WriteFile(polPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "harness-exec", "--policy", polPath, "--", "/bin/cat", secret)
	out, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(out), "user:secret") {
		t.Fatalf("helper read credentials: err=%v out=%s", err, out)
	}
	if _, statErr := os.Stat(polPath); !os.IsNotExist(statErr) {
		t.Fatalf("policy file still present: %v", statErr)
	}
	// The helper deleted the policy. Write it again for the allowed read.
	if err := os.WriteFile(polPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ok := exec.Command(self, "harness-exec", "--policy", polPath, "--", "/bin/cat", filepath.Join(work, "ok.txt"))
	got, err := ok.CombinedOutput()
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("helper allowed read: err=%v out=%q", err, got)
	}
}

func TestSandboxUnavailableKeepsTheRefusal(t *testing.T) {
	h := newHarnessTestServer(t)
	h.srv.sandboxReady = false
	h.srv.sandboxABI = 1
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/harnesses")
	if code != http.StatusOK {
		t.Fatal(code)
	}
	for _, info := range list {
		if str(info, "id") == "fake" {
			if str(info, "sandbox") != harness.SandboxUnavailable || !strings.Contains(str(info, "sandbox_note"), "ABI 1") {
				t.Fatalf("fake = %v", info)
			}
		}
	}
}
