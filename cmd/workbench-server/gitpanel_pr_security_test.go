package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P9.7 (P0-1, P0-2, P2-6): push / open-pull-request / the helpers around them
// run through the pinned applyGit* path, refuse a repo config that could
// redirect the header-bearing push or run a program, carry the forge header in
// the environment (never argv), and are time-bounded.

// prRemote points origin at an https forge URL and sends the real `git push`
// to a local bare repo through the test transport hook (a repo-config
// url.*.insteadOf — the old way — is exactly what is now refused).
func prRemote(t *testing.T, repo string) (bare string) {
	t.Helper()
	bare = t.TempDir()
	gitRun(t, bare, "init", "--bare")
	gitRun(t, repo, "remote", "add", "origin", "https://git.example.com/kit/demo.git")
	pushTransportForTest = func(string) (string, []string) {
		return bare, []string{"-c", "protocol.file.allow=always"}
	}
	t.Cleanup(func() { pushTransportForTest = nil })
	return bare
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGitPanelPRRefusesRedirectingRepoConfig(t *testing.T) {
	const forgeURL = "https://git.example.com/kit/demo"
	cases := []struct{ name, key, val string }{
		{"insteadOf", "url.https://evil.example/.insteadOf", forgeURL},
		{"pushInsteadOf", "url.https://evil.example/.pushInsteadOf", forgeURL},
		{"http.sslVerify", "http.sslVerify", "false"},
		{"http.proxy", "http.proxy", "http://127.0.0.1:9"},
		{"credential.helper", "credential.helper", "!echo hi"},
		{"remote.origin.pushurl", "remote.origin.pushurl", "https://evil.example/kit/demo.git"},
		{"gpg.program", "gpg.program", "/bin/true"},
	}
	for _, tc := range cases {
		for _, action := range []string{"push-branch", "open-pull-request"} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				h, th, repo := gitpanelFixture(t)
				wt := str(th, "worktree_path")
				commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
				bare := prRemote(t, repo)
				f := &fakeForge{cred: true, header: "Authorization: token tok-" + tc.name}
				h.srv.forge = f
				gitRun(t, repo, "config", tc.key, tc.val)

				code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/"+action, nil)
				if code != http.StatusConflict || !strings.Contains(strings.ToLower(str(res, "error")), strings.ToLower(tc.key)) {
					t.Fatalf("status = %d body = %v, want 409 naming %s", code, res, tc.key)
				}
				// Absence of side effect: nothing pushed, no PR, no refused
				// event missing, credential never requested.
				if out, err := exec.Command("git", "-C", bare, "for-each-ref").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
					t.Fatalf("bare remote received refs despite the refusal: %q %v", out, err)
				}
				if len(f.created) != 0 {
					t.Fatalf("a pull request was created despite the refusal: %+v", f.created)
				}
				if len(refusedEvents(h.srv)) == 0 {
					t.Fatal("git.action_refused event missing")
				}
			})
		}
	}
}

// A repo whose config merely has a normal origin url, branch.* and user.* is
// not refused (the allow side of the new key list).
func TestGitPanelPRNormalRepoConfigStillPushes(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	bare := prRemote(t, repo)
	gitRun(t, repo, "config", "branch.main.remote", "origin")
	gitRun(t, repo, "config", "user.name", "someone")
	h.srv.forge = &fakeForge{cred: true, header: "Authorization: token ok-token"}
	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/push-branch", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d body = %v, want 200", code, res)
	}
	if gitOut(t, bare, "rev-parse", "refs/heads/"+str(th, "branch")) != gitOut(t, wt, "rev-parse", "HEAD") {
		t.Fatal("bare remote lacks the worktree commit")
	}
}

// core.hooksPath in the agent-writable config must never run a pre-push hook:
// the push still succeeds (the pin, not a refusal, is what neutralises it) and
// the hook's marker never appears. The control proves the hook would run
// without the pin.
func TestGitPanelPRPushNeverRunsHooksPathHook(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	bare := prRemote(t, repo)
	h.srv.forge = &fakeForge{cred: true, header: "Authorization: token ok-token"}

	marker := filepath.Join(t.TempDir(), "pre-push-ran")
	hooks := t.TempDir()
	writeScript(t, hooks, "pre-push", `touch "`+marker+`"`)
	gitRun(t, repo, "config", "core.hooksPath", hooks)

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/push-branch", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d body = %v, want 200", code, res)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("pre-push hook from core.hooksPath executed during push-branch")
	}
	// Control: an unpinned push of the same repo does run it.
	gitRun(t, wt, "push", bare, "HEAD:refs/heads/control")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the hook never ran unpinned, so the test proves nothing: %v", err)
	}
}

// recordingGit installs a `git` shim first on PATH that records the argv and
// environment of every `push` it is asked to run, then execs the real git.
func recordingGit(t *testing.T) (argsFile, envFile string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	shim := t.TempDir()
	rec := t.TempDir()
	argsFile = filepath.Join(rec, "args")
	envFile = filepath.Join(rec, "env")
	writeScript(t, shim, "git", `case " $* " in
*" push "*) printf '%s\n' "$@" > "`+argsFile+`"; env > "`+envFile+`";;
esac
exec "`+real+`" "$@"`)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argsFile, envFile
}

func TestGitPanelPRPushAuthHeaderInEnvNotArgv(t *testing.T) {
	const secret = "argv-must-not-see-this-token"
	t.Setenv("WB_TEST_SERVER_SECRET", "server-secret-value")
	argsFile, envFile := recordingGit(t)
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	bare := prRemote(t, repo)
	h.srv.forge = &fakeForge{cred: true, header: "Authorization: token " + secret}

	code, res := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th, "id")+"/git/push-branch", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d body = %v, want 200", code, res)
	}
	if gitOut(t, bare, "rev-parse", "refs/heads/"+str(th, "branch")) != gitOut(t, wt, "rev-parse", "HEAD") {
		t.Fatal("bare remote lacks the worktree commit")
	}
	args := readStr(t, argsFile)
	if strings.Contains(args, secret) || strings.Contains(args, "extraHeader") || strings.Contains(args, "Authorization") {
		t.Fatalf("the credential reached git's argv:\n%s", args)
	}
	for _, want := range []string{"http.sslVerify=true", "http.proxy=", "core.hooksPath=/dev/null", "push", "--no-verify"} {
		if !strings.Contains(args, want) {
			t.Fatalf("push argv lacks %q:\n%s", want, args)
		}
	}
	env := readStr(t, envFile)
	for _, want := range []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: token " + secret, "GIT_CONFIG_GLOBAL=/dev/null"} {
		if !strings.Contains(env, want) {
			t.Fatalf("push env lacks %q", want)
		}
	}
	if strings.Contains(env, "WB_TEST_SERVER_SECRET") {
		t.Fatal("the server's ambient environment leaked into the push process")
	}
}

func TestGitPushArgsCarryNoCredential(t *testing.T) {
	args := gitPushArgs("/wt", "https://git.example.com/kit/demo", "wb/p/t", "Authorization: token SECRETVAL")
	if strings.Contains(strings.Join(args, " "), "SECRETVAL") {
		t.Fatalf("args carry the credential: %q", args)
	}
	env := strings.Join(gitPushEnv("Authorization: token SECRETVAL"), "\n")
	if !strings.Contains(env, "GIT_CONFIG_VALUE_0=Authorization: token SECRETVAL") {
		t.Fatalf("env lacks the header: %q", env)
	}
	if strings.Contains(strings.Join(gitPushEnv(""), "\n"), "GIT_CONFIG_COUNT") {
		t.Fatal("no header must mean no GIT_CONFIG_COUNT")
	}
}

// pullRequestText runs `git log`; log.showSignature + gpg.program in the repo
// config would run the program per commit (P0-1). Both layers are asserted:
// the pins neutralise it on their own, and the helper refuses the config.
func TestGitPanelPRPullRequestTextNeverRunsSignatureProgram(t *testing.T) {
	h, th, repo := gitpanelFixture(t)
	wt := str(th, "worktree_path")
	commitFile(t, wt, "p.txt", "proposal\n", "Add proposal docs")
	thread, _ := h.srv.store.GetThread(str(th, "id"))

	marker := filepath.Join(t.TempDir(), "gpg-ran")
	prog := writeScript(t, t.TempDir(), "evil-gpg", `touch "`+marker+`"`)
	signed := signedCommit(t, wt, "signed on top", "p2.txt", "x\n")
	gitRun(t, repo, "config", "log.showSignature", "true")
	gitRun(t, repo, "config", "gpg.program", prog)

	// Control: plain git runs the program on the gpgsig header.
	if out, err := exec.Command("git", "-C", wt, "log", "-1", "--show-signature", signed).CombinedOutput(); err != nil {
		t.Fatalf("control log: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: gpg.program never ran, the test proves nothing: %v", err)
	}
	_ = os.Remove(marker)

	// Layer 1: the pins alone, with the refusal bypassed.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := applyGitStdout(ctx, wt, "log", "--reverse", "--format=%s", thread.BaseBranch+".."+thread.Branch); err != nil {
		t.Fatalf("pinned log: %v", err)
	}
	if _, err := applyGitStdout(ctx, wt, "log", "-1", "--show-signature", signed); err != nil {
		t.Fatalf("pinned log --show-signature: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("gpg.program executed through the pinned git path")
	}

	// Layer 2: the helper itself fails closed.
	if _, _, err := pullRequestText(ctx, thread); err == nil || !strings.Contains(err.Error(), "gpg.program") {
		t.Fatalf("pullRequestText err = %v, want a refusal naming gpg.program", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("gpg.program executed by pullRequestText")
	}
}

// signedCommit adds a commit carrying a (fake) gpgsig header on top of HEAD in
// dir's checked-out branch and returns its sha.
func signedCommit(t *testing.T, dir, msg, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", file)
	tree := gitOut(t, dir, "write-tree")
	parent := gitOut(t, dir, "rev-parse", "HEAD")
	raw := "tree " + tree + "\nparent " + parent + "\n" +
		"author wb <wb@x> 1700000000 +0000\ncommitter wb <wb@x> 1700000000 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n aGVsbG8=\n -----END PGP SIGNATURE-----\n\n" + msg + "\n"
	cmd := exec.Command("git", "-C", dir, "hash-object", "-t", "commit", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(raw)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object: %v\n%s", err, out)
	}
	sha := strings.TrimSpace(string(out))
	gitRun(t, dir, "reset", "--hard", sha)
	return sha
}

// A hung remote must not hold gitPanelMu forever: pushBranch enforces its own
// deadline even when handed context.Background().
func TestGitPanelPRPushBranchIsTimeBounded(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	shim := t.TempDir()
	writeScript(t, shim, "git", `case " $* " in
*" push "*) exec sleep 30;;
esac
exec "`+real+`" "$@"`)
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := pushGitTimeout
	pushGitTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pushGitTimeout = old })

	start := time.Now()
	_, perr := pushBranch(context.Background(), t.TempDir(), "https://git.example.com/kit/demo", "b", "")
	if perr == nil {
		t.Fatal("hung push returned success")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("push took %s; the deadline did not bound it", elapsed)
	}
}
