package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Operator Merge Token (human UI merges/reviews): the operator's personal
// token rides under the namespaced keychain account opmerge/<canonical-host>.
// These tests pin the agent-isolation invariant (the opmerge namespace never
// leaks into giteaTokenFor / forgeStoredHostToken / git push env), the
// scoped credentials API, the per-call action client swap, and the 405 hint.

func newOperatorTestKeychain(t *testing.T, h *testServer) {
	t.Helper()
	kc, err := newSealedFileKeychain(h.srv.cfg.DataDir, "operator-test-keychain-passphrase-1234")
	if err != nil {
		t.Fatalf("newSealedFileKeychain: %v", err)
	}
	h.srv.keychain = kc
}

// TestOperatorMergeTokenScopeAPI pins the scoped credentials API: PUT with
// scope "operator" stores under opmerge/<host> (and reports
// has_operator_token on GET), an unknown scope is a 400, and DELETE with
// ?scope=operator removes ONLY the operator token — never the main host
// token.
func TestOperatorMergeTokenScopeAPI(t *testing.T) {
	h := newTestServerWith(t, nil)
	newOperatorTestKeychain(t, h)

	const mainTok = "main-forge-token-abc"
	const opTok = "operator-merge-token-xyz"

	// Store the main host token first, then the operator token for the same host.
	if code, res := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host": "git.example.com", "token": mainTok,
	}); code != http.StatusOK || str(res, "scope") != "default" {
		t.Fatalf("save main token: status=%d body=%v", code, res)
	}
	if code, res := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host": "git.example.com", "token": opTok, "scope": "operator",
	}); code != http.StatusOK || str(res, "scope") != "operator" || res["stored"] != true {
		t.Fatalf("save operator token: status=%d body=%v", code, res)
	}

	// Agent isolation: the operator token must NOT leak into the forge's
	// host-token lookup or the stored-host-token lookup.
	if got, _ := h.srv.giteaTokenFor("git.example.com"); got == opTok {
		t.Fatal("operator token leaked into giteaTokenFor")
	}
	if stored, _ := h.srv.forgeStoredHostToken(context.Background(), "git.example.com"); stored == opTok {
		t.Fatal("operator token leaked into forgeStoredHostToken")
	}
	tok, err := h.srv.operatorMergeTokenFor("git.example.com")
	if err != nil || tok == "" {
		t.Fatalf("operator token not readable via operatorMergeTokenFor (tok=%q err=%v)", tok, err)
	}

	// GET reports has_operator_token per host and never leaks secret values.
	code, listRes := h.reqJSON(http.MethodGet, "/api/v1/forge/credentials", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status=%d body=%v", code, listRes)
	}
	raw, _ := json.Marshal(listRes)
	if strings.Contains(string(raw), opTok) || strings.Contains(string(raw), mainTok) {
		t.Fatalf("credentials list leaked a token: %s", raw)
	}
	hosts, _ := listRes["hosts"].([]any)
	if len(hosts) != 1 {
		t.Fatalf("hosts len = %d (%v), want 1", len(hosts), hosts)
	}
	m := hosts[0].(map[string]any)
	if m["has_operator_token"] != true {
		t.Fatalf("has_operator_token = %v, want true (%v)", m["has_operator_token"], m)
	}

	// An unknown scope is rejected.
	if code, res := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host": "git.example.com", "token": "whatever", "scope": "bogus",
	}); code != http.StatusBadRequest {
		t.Fatalf("bogus scope: status=%d body=%v", code, res)
	}

	// DELETE ?scope=operator removes only the operator token; the main host
	// token survives (giteaTokenFor still resolves it).
	if code, res := h.reqJSON(http.MethodDelete, "/api/v1/forge/credentials/git.example.com?scope=operator", nil); code != http.StatusOK || str(res, "scope") != "operator" {
		t.Fatalf("delete operator scope: status=%d body=%v", code, res)
	}
	if got, _ := h.srv.giteaTokenFor("git.example.com"); got != mainTok {
		t.Fatalf("main token clobbered after scoped delete: %q", got)
	}
	if tok, _ := h.srv.operatorMergeTokenFor("git.example.com"); tok != "" {
		t.Fatalf("operator token survived scoped delete: %q", tok)
	}

	// Deleting the main host token leaves the (already-deleted here) opmerge
	// entry clean — re-store an operator token to pin the independence.
	if code, _ := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host": "git.example.com", "token": opTok, "scope": "operator",
	}); code != http.StatusOK {
		t.Fatalf("re-save operator token: %d", code)
	}
	if code, res := h.reqJSON(http.MethodDelete, "/api/v1/forge/credentials/git.example.com", nil); code != http.StatusOK || str(res, "scope") != "default" {
		t.Fatalf("delete default scope: status=%d body=%v", code, res)
	}
	if tok, _ := h.srv.operatorMergeTokenFor("git.example.com"); tok != opTok {
		t.Fatalf("operator token removed with the main host token: %q", tok)
	}
}

// operatorActionForge is an httptest Gitea speaking just enough of the REST
// API for actOnThreadPullRequest: it records the Authorization header of the
// merge call and can be flipped to the 405 "User not allowed to merge PR"
// refusal for the bot token.
type operatorActionForge struct {
	*httptest.Server
	botTok     string
	opTok      string
	mergeAuth  string
	notAllowed bool
	mu         sync.Mutex
}

func newOperatorActionForge(botTok, opTok string) *operatorActionForge {
	f := &operatorActionForge{botTok: botTok, opTok: opTok}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		auth := r.Header.Get("Authorization")
		notAllowed := f.notAllowed
		f.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/merge") {
			f.mu.Lock()
			f.mergeAuth = auth
			f.mu.Unlock()
			// The bot account refuses merges; the operator token passes.
			if auth == "token "+botTok && notAllowed {
				w.WriteHeader(http.StatusMethodNotAllowed)
				fmt.Fprint(w, `{"message":"User not allowed to merge PR"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		// The link-time PR lookup; comment/review listings and anything
		// else get an empty array like the rest of the Gitea list endpoints.
		// The link-time PR lookup; comment/review listings and anything
		// else get an empty array like the rest of the Gitea list endpoints.
		// The PR URL carries the httptest port, so the merge POST lands here too.
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"state":"success","total_count":0,"statuses":[]}`)
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/kit/demo/pulls/18":
			fmt.Fprint(w, `{"number":18,"title":"operator merge test","state":"open","merged":false,"mergeable":true,"html_url":"https://git.example.com/kit/demo/pulls/18","head":{"ref":"f","sha":"aaa"},"base":{"ref":"main"},"user":{"login":"kit"}}`)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	return f
}

func (f *operatorActionForge) setNotAllowed(v bool) {
	f.mu.Lock()
	f.notAllowed = v
	f.mu.Unlock()
}

func (f *operatorActionForge) auth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mergeAuth
}

// setupOperatorActionHarness builds a Server with a Gitea forge whose host
// matches the linked PR's repo URL (git.example.com), a sealed keychain, and
// a linked PR for tid/prID.
func setupOperatorActionHarness(t *testing.T, f *operatorActionForge, botTok string) (*testServer, string, string) {
	t.Helper()
	h := newTestServerWith(t, nil)
	newOperatorTestKeychain(t, h)
	h.srv.forge = &scmspkg.Gitea{Token: botTok, TokenHost: "git.example.com", Client: f.Client()}

	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "operator merge test"})
	tid := str(th, "id")

	linkTool := &linkPullRequestTool{server: h.srv, threadID: tid}
	r := linkTool.Execute(map[string]interface{}{"url": "https://git.example.com/kit/demo/pulls/18"})
	if r.Error != "" {
		t.Fatalf("link error: %s", r.Error)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(r.Output), &out)
	return h, tid, out["pr_id"].(string)
}

// TestOperatorMergeTokenUsedForAction pins that a stored operator token is
// used for the UI merge action (the Authorization header carries the
// operator token, not the bot token), and that the merge succeeds.
func TestOperatorMergeTokenUsedForAction(t *testing.T) {
	const botTok = "bot-account-token-q1"
	const opTok = "operator-personal-token-q2"
	f := newOperatorActionForge(botTok, opTok)
	f.setNotAllowed(true) // bot cannot merge

	h, tid, prID := setupOperatorActionHarness(t, f, botTok)

	// Without the operator token the bot is refused — 403 with the hint.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{"action": "merge"})
	if code != http.StatusForbidden || !strings.Contains(str(body, "error"), "Operator Merge Token") {
		t.Fatalf("merge without operator token: status=%d body=%v", code, body)
	}
	if f.auth() != "token "+botTok {
		t.Fatalf("first attempt should have used the bot token, got %q", f.auth())
	}

	// Store the operator token; the retry must ride it.
	if code, res := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host": "git.example.com", "token": opTok, "scope": "operator",
	}); code != http.StatusOK {
		t.Fatalf("save operator token: %d %v", code, res)
	}
	code, body = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{"action": "merge"})
	if code != http.StatusOK {
		t.Fatalf("merge with operator token: status=%d body=%v", code, body)
	}
	if f.auth() != "token "+opTok {
		t.Fatalf("merge used %q, want the operator token", f.auth())
	}

	// The bot token must still be the fallback for reads: nothing about the
	// operator token leaks into giteaTokenFor.
	if got, _ := h.srv.giteaTokenFor("git.example.com"); got == opTok {
		t.Fatal("operator token leaked into giteaTokenFor after action")
	}
}

// TestOperatorMergeTokenAbsentFallsBack pins the zero-regression invariant:
// with no operator token stored, the action rides the existing s.forge
// credential (the bot token) exactly as before.
func TestOperatorMergeTokenAbsentFallsBack(t *testing.T) {
	const botTok = "bot-account-token-r1"
	f := newOperatorActionForge(botTok, "operator-personal-token-r2")
	f.setNotAllowed(false) // bot CAN merge in this world

	h, tid, prID := setupOperatorActionHarness(t, f, botTok)

	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/pulls/"+prID+"/action", map[string]any{"action": "merge"})
	if code != http.StatusOK {
		t.Fatalf("merge without operator token configured: status=%d body=%v", code, body)
	}
	if f.auth() != "token "+botTok {
		t.Fatalf("fallback merge used %q, want the bot token", f.auth())
	}
}
