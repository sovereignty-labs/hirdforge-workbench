package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// P9.7 (P0-3): GET /api/v1/threads/{id}/diff ran bare `git diff` in the
// agent-writable worktree, so diff.external / diff.<driver>.textconv in its
// repo config (or GIT_EXTERNAL_DIFF in the server's environment) executed on a
// GET. The endpoint now refuses unsafe config, runs pinned with the allowlisted
// environment, and passes --no-ext-diff --no-textconv.

func TestThreadDiffNeverRunsExternalDiffOrTextconv(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	id := str(th, "id")

	markDir := t.TempDir()
	extMarker := filepath.Join(markDir, "external-ran")
	txtMarker := filepath.Join(markDir, "textconv-ran")
	envMarker := filepath.Join(markDir, "env-external-ran")
	extProg := writeScript(t, markDir, "ext", `touch "`+extMarker+`"; exit 0`)
	txtProg := writeScript(t, markDir, "textconv", `touch "`+txtMarker+`"; cat "$1"`)
	envProg := writeScript(t, markDir, "envext", `touch "`+envMarker+`"; exit 0`)

	// Attack surface: a tracked txt file with an attribute naming a textconv
	// driver, plus a global diff.external and a GIT_EXTERNAL_DIFF in the server
	// process environment.
	commitFile(t, wt, ".gitattributes", "*.txt diff=evil\n", "attrs")
	gitRun(t, repo, "config", "diff.evil.textconv", txtProg)
	gitRun(t, repo, "config", "diff.external", extProg)
	t.Setenv("GIT_EXTERNAL_DIFF", envProg)
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("one\nunstaged change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "b.txt")

	// Control: unpinned `git diff` executes each driver, so the absence below is
	// the endpoint's doing and not a vacuous setup. (An external diff pre-empts
	// textconv and the env var pre-empts diff.external, so each is exercised
	// separately.)
	noEnv := func() []string {
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "GIT_EXTERNAL_DIFF=") {
				env = append(env, kv)
			}
		}
		return env
	}
	for _, c := range []struct {
		marker string
		env    []string
		args   []string
	}{
		{envMarker, os.Environ(), []string{"diff"}},
		{extMarker, noEnv(), []string{"diff"}},
		{txtMarker, noEnv(), []string{"diff", "--no-ext-diff", "--cached"}},
		{txtMarker, noEnv(), []string{"diff", "--no-ext-diff"}},
	} {
		cmd := exec.Command("git", append([]string{"-C", wt}, c.args...)...)
		cmd.Env = c.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("control git %v: %v\n%s", c.args, err, out)
		}
		if _, err := os.Stat(c.marker); err != nil {
			t.Fatalf("control: %s never ran unpinned (git %v), so the test proves nothing", filepath.Base(c.marker), c.args)
		}
		_ = os.Remove(c.marker)
	}

	code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+id+"/diff", nil)
	if code != http.StatusOK {
		t.Fatalf("diff status = %d body = %v, want 200", code, res)
	}
	for _, m := range []string{extMarker, txtMarker, envMarker} {
		if _, err := os.Stat(m); err == nil {
			t.Fatalf("%s executed during GET /diff", filepath.Base(m))
		}
	}
	if !strings.Contains(str(res, "unstaged"), "+unstaged change") {
		t.Fatalf("unstaged diff = %q, want the real patch text (not converted/empty)", str(res, "unstaged"))
	}
	if !strings.Contains(str(res, "staged"), "+staged") {
		t.Fatalf("staged diff = %q", str(res, "staged"))
	}
}

// A config that declares a program-executing key is refused (409) before any
// git runs on the GET; the planted program never runs.
func TestThreadDiffRefusesHostileRepoConfig(t *testing.T) {
	for _, hc := range hostileConfigs() {
		t.Run(hc.name, func(t *testing.T) {
			h, th, repo := gitpanelFixture(t)
			marker := filepath.Join(t.TempDir(), "ran")
			hc.plant(t, repo, marker)
			code, res := h.reqJSON(http.MethodGet, "/api/v1/threads/"+str(th, "id")+"/diff", nil)
			if code != http.StatusConflict && code != http.StatusInternalServerError {
				t.Fatalf("status = %d body = %v, want a loud refusal", code, res)
			}
			if code == http.StatusConflict && !strings.Contains(str(res, "error"), hc.key) {
				t.Fatalf("409 body %v does not name %s", res, hc.key)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("the planted program ran")
			}
			if len(refusedEvents(h.srv)) == 0 {
				t.Fatal("git.action_refused event missing")
			}
		})
	}
}
