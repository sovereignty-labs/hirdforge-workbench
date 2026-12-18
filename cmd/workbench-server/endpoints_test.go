package main

// --- Task 9.4 acceptance: connected endpoints + effort passthrough ---------
//
// The spec's acceptance lines: two endpoints configured, the picker shows
// both model lists; a turn against endpoint A does not send endpoint B's
// key; effort "high" appears on the wire; omitting effort omits the field.
// Plus the secret boundary (the key in no SQLite table, no event, no
// response) and the migration (the env URL is the installed default).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// modelsStub is a stub inference server that serves both GET /v1/models
// (the probe) and POST /v1/chat/completions (the turn), recording the
// Authorization header and the raw body of every inference call.
type modelsStub struct {
	mu     sync.Mutex
	models []string
	auths  []string
	bodies []string
	server *httptest.Server
}

func newModelsStub(t *testing.T, models ...string) *modelsStub {
	t.Helper()
	s := &modelsStub{models: models}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			data := make([]map[string]string, 0, len(s.models))
			for _, m := range s.models {
				data = append(data, map[string]string{"id": m})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.auths = append(s.auths, r.Header.Get("Authorization"))
			s.bodies = append(s.bodies, string(body))
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"Message": map[string]any{"role": "assistant", "content": "ok"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *modelsStub) base() string { return s.server.URL }

func (s *modelsStub) auth(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.auths) {
		return ""
	}
	return s.auths[n-1]
}

func (s *modelsStub) body(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 1 || n > len(s.bodies) {
		return ""
	}
	return s.bodies[n-1]
}

func (s *modelsStub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// TestMigrateDefaultEndpoint is the Task 9.4 migration: the env inference
// URL is installed as the "default" endpoint when no row exists, the env
// key lands in the keychain (env-wins, the Phase 6 bearer posture), the
// install is idempotent, and existing rows are never re-installed over.
func TestMigrateDefaultEndpoint(t *testing.T) {
	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = "http://litellm:4000/v1"
		c.InferenceAPIKey = "env-key"
	})
	h.srv.keychain = fk
	h.srv.migrateDefaultEndpoint()

	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if code != http.StatusOK || len(list) != 1 {
		t.Fatalf("list after migrate: status = %d, list = %v", code, list)
	}
	if str(list[0], "name") != "default" || str(list[0], "base_url") != "http://litellm:4000/v1" {
		t.Fatalf("migrated row = %v, want default / the env URL", list[0])
	}
	account := inferenceKeyAccount("http://litellm:4000/v1")
	if str(list[0], "auth_ref") != account {
		t.Fatalf("auth_ref = %v, want the keychain account %q", str(list[0], "auth_ref"), account)
	}
	if fk.m[account] != "env-key" {
		t.Fatalf("keychain holds %v, want the env key under %q", fk.m, account)
	}

	// Idempotent: a second install is a no-op.
	h.srv.migrateDefaultEndpoint()
	_, list = h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if len(list) != 1 {
		t.Fatalf("second migrate: %d endpoints, want 1 (idempotent)", len(list))
	}

	// Existing rows are never re-installed over: a changed env URL is
	// ignored once the operator has endpoints.
	h.srv.cfg.InferenceURL = "http://other:9999/v1"
	h.srv.migrateDefaultEndpoint()
	_, list = h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if len(list) != 1 || str(list[0], "base_url") != "http://litellm:4000/v1" {
		t.Fatalf("re-install over existing rows: %v", list)
	}
}

// TestMigrateDefaultEndpointKeychainFault: a keychain that cannot store
// still gets the row (the env key works for this launch) — loud, never a
// silent skip, never a plaintext file.
func TestMigrateDefaultEndpointKeychainFault(t *testing.T) {
	fk := &fakeKeychain{setErr: errors.New("no secret service")}
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = "http://litellm:4000/v1"
		c.InferenceAPIKey = "env-key"
	})
	h.srv.keychain = fk
	h.srv.migrateDefaultEndpoint()

	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if code != http.StatusOK || len(list) != 1 {
		t.Fatalf("list after migrate: status = %d, list = %v", code, list)
	}
	if str(list[0], "auth_ref") != inferenceKeyAccount("http://litellm:4000/v1") {
		t.Fatalf("auth_ref = %v, want the account (the env key covers this launch)", str(list[0], "auth_ref"))
	}
	if len(fk.m) != 0 {
		t.Fatalf("the faulting keychain must hold nothing, holds %v", fk.m)
	}
}

// TestEndpointCRUD is the settings surface: create (key to the keychain,
// or "none"), list (sanitized), update (name / base_url / api_key),
// archive. The key is in no response.
//
// The endpoint URLs are loopback ports nothing listens on: create runs a model
// probe, and an unresolvable hostname (litellm:4000) costs the probe client's
// full 10s timeout per endpoint. A refused connect is instant and still
// exercises the probe-failure path; the key account derives from the URL, so
// every assertion below is unchanged.
func TestEndpointCRUD(t *testing.T) {
	fk := &fakeKeychain{}
	h := newTestServerWith(t, nil)
	h.srv.keychain = fk

	// Create with a key: the keychain holds it, the response does not.
	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "litellm", "base_url": "http://127.0.0.1:1/v1", "api_key": "sekret-1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, ep)
	}
	id := str(ep, "id")
	account := inferenceKeyAccount("http://127.0.0.1:1/v1")
	if str(ep, "auth_ref") != account {
		t.Fatalf("auth_ref = %v, want %q", str(ep, "auth_ref"), account)
	}
	if fk.m[account] != "sekret-1" {
		t.Fatalf("keychain holds %v, want sekret-1 under %q", fk.m, account)
	}
	if strings.Contains(fmt.Sprint(ep), "sekret-1") {
		t.Fatalf("the create response carries the key: %v", ep)
	}

	// Create without a key: the "none" sentinel.
	code, ep2 := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "local", "base_url": "http://127.0.0.1:2/v1",
	})
	if code != http.StatusCreated || str(ep2, "auth_ref") != "none" {
		t.Fatalf("create keyless: status = %d, body = %v", code, ep2)
	}

	// The list is sanitized and complete.
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if code != http.StatusOK || len(list) != 2 {
		t.Fatalf("list: status = %d, list = %v", code, list)
	}
	if strings.Contains(fmt.Sprint(list), "sekret-1") {
		t.Fatalf("the list carries the key: %v", list)
	}

	// Update the name.
	code, up := h.reqJSON(http.MethodPatch, "/api/v1/endpoints/"+id, map[string]any{"name": "litellm-renamed"})
	if code != http.StatusOK || str(up, "name") != "litellm-renamed" {
		t.Fatalf("update name: status = %d, body = %v", code, up)
	}

	// Clear the key: auth_ref "none", the keychain entry deleted.
	code, up = h.reqJSON(http.MethodPatch, "/api/v1/endpoints/"+id, map[string]any{"api_key": ""})
	if code != http.StatusOK || str(up, "auth_ref") != "none" {
		t.Fatalf("clear key: status = %d, body = %v", code, up)
	}
	if _, ok := fk.m[account]; ok {
		t.Fatalf("the cleared key must be deleted from the keychain, holds %v", fk.m)
	}

	// Archive: gone from the list.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/endpoints/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("archive: status = %d", code)
	}
	_, list = h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if len(list) != 1 {
		t.Fatalf("list after archive: %v, want only the keyless endpoint", list)
	}
}

// TestEndpointKeyNeverPersistedOrLogged is the secret boundary (the donor's
// three invariants, re-derived for the v2 line): the key is in no SQLite
// table, in no event payload, and in no API response. The positive control
// (the keychain DOES hold it) proves the scan is real.
func TestEndpointKeyNeverPersistedOrLogged(t *testing.T) {
	const sentinel = "SENTINEL-KEY-DO-NOT-LEAK-9f3a"
	fk := &fakeKeychain{}
	h := newTestServerWith(t, nil)
	h.srv.keychain = fk

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "secreted", "base_url": "http://secreted:4000/v1", "api_key": sentinel,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, ep)
	}
	id := str(ep, "id")

	// Positive control: the keychain holds the key.
	if fk.m[inferenceKeyAccount("http://secreted:4000/v1")] != sentinel {
		t.Fatalf("positive control failed: the keychain holds %v", fk.m)
	}

	// Every SQLite table, dumped whole: the sentinel is in none.
	db, err := sql.Open("sqlite", h.dataDir+"/state.sqlite")
	if err != nil {
		t.Fatalf("open state db: %v", err)
	}
	defer db.Close()
	tables := map[string]string{
		"projects":            `SELECT COALESCE(path,'') || COALESCE(repo_url,'') || default_model || created_at || COALESCE(archived_at,'') FROM projects`,
		"threads":             `SELECT COALESCE(title,'') || COALESCE(branch,'') || COALESCE(base_branch,'') || COALESCE(worktree_path,'') || COALESCE(model_override,'') || COALESCE(live_session,'') || COALESCE(archived_at,'') || COALESCE(endpoint_id,'') || COALESCE(effort,'') || access_mode FROM threads`,
		"sessions":            `SELECT COALESCE(task,'') || COALESCE(model,'') || COALESCE(mode,'') || COALESCE(started_at,'') || COALESCE(finished_at,'') || COALESCE(final_content,'') || COALESCE(error,'') FROM sessions`,
		"inference_endpoints": `SELECT COALESCE(name,'') || COALESCE(base_url,'') || auth_ref || created_at || COALESCE(archived_at,'') FROM inference_endpoints`,
		"turns":               `SELECT COALESCE(session_id,'') || endpoint_id || model || COALESCE(effort,'') || access_mode || state || COALESCE(started_at,'') || COALESCE(finished_at,'') FROM turns`,
		"messages":            `SELECT role || text || COALESCE(attachments_json,'') || created_at FROM messages`,
		"events":              `SELECT kind || COALESCE(payload_json,'') FROM events`,
	}
	for table, query := range tables {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("%s query: %v", table, err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatalf("%s scan: %v", table, err)
			}
			if strings.Contains(v, sentinel) {
				t.Fatalf("the sentinel appeared in table %s — secret boundary breached", table)
			}
		}
		rows.Close()
	}

	// The API responses carry no key either.
	for _, path := range []string{"/api/v1/endpoints", "/api/v1/endpoints/" + id} {
		code, body := h.reqJSON(http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, code)
		}
		if strings.Contains(fmt.Sprint(body), sentinel) {
			t.Fatalf("GET %s carries the key: %v", path, body)
		}
	}
}

// TestTurnSendsOwnEndpointKey is the spec's key-isolation line: a turn
// against endpoint A sends A's key — endpoint B's key never reaches the
// wire, and B's server sees no call at all.
func TestTurnSendsOwnEndpointKey(t *testing.T) {
	repo := newCommittedRepo(t)
	stubA := newModelsStub(t, "qwen")
	stubB := newModelsStub(t, "qwen")
	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen"}
		c.DefaultModel = "qwen"
	})
	h.srv.keychain = fk

	code, epA := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "A", "base_url": stubA.base(), "api_key": "key-A",
	})
	if code != http.StatusCreated {
		t.Fatalf("create A: status = %d, body = %v", code, epA)
	}
	code, epB := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "B", "base_url": stubB.base(), "api_key": "key-B",
	})
	if code != http.StatusCreated {
		t.Fatalf("create B: status = %d, body = %v", code, epB)
	}

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Point the thread at A.
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"endpoint_id": str(epA, "id")})
	if code != http.StatusOK {
		t.Fatalf("patch endpoint: status = %d", code)
	}

	// The turn runs against A with A's key.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	if got := stubA.auth(1); got != "Bearer key-A" {
		t.Fatalf("endpoint A's call carried %q, want Bearer key-A", got)
	}
	if n := stubB.calls(); n != 0 {
		t.Fatalf("endpoint B saw %d calls, want 0 (its key never reaches the wire)", n)
	}
}

// TestLaneSwapSelectsEndpointAndModel is the session lane contract: with no
// env model list, each endpoint's /v1/models probe is the allow-list (a
// LiteLLM proxy's role names). One PATCH sets endpoint and model together.
// The next turn hits that endpoint with that model name. A model the new
// endpoint did not probe is a 400, and the other endpoint sees no call.
func TestLaneSwapSelectsEndpointAndModel(t *testing.T) {
	repo := newCommittedRepo(t)
	worker := newModelsStub(t, "worker", "fast")
	medium := newModelsStub(t, "medium")
	h := newTestServerWith(t, func(c *Config) {
		// The test harness defaults Models to [qwen]. Clear it: a connected
		// LiteLLM has no env allow-list, and the probe is the lane list.
		c.Models = nil
		c.DefaultModel = ""
	})

	code, epW := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "litellm-a", "base_url": worker.base() + "/v1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create worker endpoint: status = %d, body = %v", code, epW)
	}
	code, epM := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "litellm-b", "base_url": medium.base() + "/v1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create medium endpoint: status = %d, body = %v", code, epM)
	}

	proj := h.openProject(repo, map[string]any{"default_model": "worker"})
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// worker is not a lane on the medium endpoint.
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"endpoint_id": str(epM, "id"),
		"model":       "worker",
	})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "medium") {
		t.Fatalf("cross-endpoint model: status = %d, body = %v", code, body)
	}

	code, patched := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"endpoint_id": str(epW, "id"),
		"model":       "worker",
	})
	if code != http.StatusOK || str(patched, "model_override") != "worker" || str(patched, "endpoint_id") != str(epW, "id") {
		t.Fatalf("lane patch: status = %d, body = %v", code, patched)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "use worker"})
	if code != http.StatusAccepted {
		t.Fatalf("post worker: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "worker" {
		t.Fatalf("worker turn = %v, want finished on worker", done)
	}
	if !strings.Contains(worker.body(1), `"model":"worker"`) {
		t.Fatalf("worker wire body = %s", worker.body(1))
	}
	if medium.calls() != 0 {
		t.Fatalf("medium endpoint saw %d calls during the worker turn", medium.calls())
	}

	// Swap the lane. The finished turn keeps worker; the next prompt uses medium.
	code, patched = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"endpoint_id": str(epM, "id"),
		"model":       "medium",
	})
	if code != http.StatusOK {
		t.Fatalf("swap: status = %d, body = %v", code, patched)
	}
	workerBefore := worker.calls()
	code, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "use medium"})
	if code != http.StatusAccepted {
		t.Fatalf("post medium: status = %d, body = %v", code, ses)
	}
	done = waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "medium" {
		t.Fatalf("medium turn = %v, want finished on medium", done)
	}
	if !strings.Contains(medium.body(1), `"model":"medium"`) {
		t.Fatalf("medium wire body = %s", medium.body(1))
	}
	if worker.calls() != workerBefore {
		t.Fatalf("worker endpoint gained calls on the medium turn: before %d after %d", workerBefore, worker.calls())
	}
}

// TestEndpointV1SuffixBase: the operator form http://host:4000/v1 (the
// 9.2 schema's example) is stored as written, probed at {base}/models,
// and normalized for the loop (which appends /v1/chat/completions) —
// no doubled suffix, and the probe cache resolves for model validation.
func TestEndpointV1SuffixBase(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "qwen")
	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.DefaultModel = "qwen" // no env list: the probe is the list
	})
	h.srv.keychain = fk
	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "suffixed", "base_url": stub.base() + "/v1", "api_key": "key-v1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, ep)
	}
	// The probe hit {base}/models (the /v1-suffix rule) and listed qwen.
	_, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if len(list) != 1 || fmt.Sprint(list[0]["models"]) != "[qwen]" {
		t.Fatalf("picker list = %v, want models [qwen] from the /v1/models probe", list)
	}

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"endpoint_id": str(ep, "id")})
	if code != http.StatusOK {
		t.Fatalf("patch: status = %d", code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" {
		t.Fatalf("session status = %v, want finished (no doubled /v1 path)", done)
	}
	if got := stub.auth(1); got != "Bearer key-v1" {
		t.Fatalf("auth = %q, want Bearer key-v1", got)
	}
}

// TestEffortOnWire is the spec's effort lines: effort "high" appears on
// the wire as reasoning_effort; omitting effort omits the field.
func TestEffortOnWire(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "qwen")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})

	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	// Thread 1: effort "high" — the field is on the wire.
	th1 := h.createThread(pid, nil)
	code, _ := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+str(th1, "id"), map[string]any{"effort": "high"})
	if code != http.StatusOK {
		t.Fatalf("patch effort: status = %d", code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th1, "id")+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))
	if !strings.Contains(stub.body(1), `"reasoning_effort":"high"`) {
		t.Fatalf("the wire body lacks reasoning_effort high: %s", stub.body(1))
	}

	// Thread 2: no effort — the field is absent, not empty. (Each turn
	// makes its own calls — the loop's non-streaming round plus the
	// streaming final turn — so assert over everything AFTER thread 1's
	// turn, not a fixed index.)
	nBefore := stub.calls()
	th2 := h.createThread(pid, nil)
	code, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+str(th2, "id")+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post 2: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))
	for i := nBefore + 1; i <= stub.calls(); i++ {
		if strings.Contains(stub.body(i), "reasoning_effort") {
			t.Fatalf("omitting effort must omit the field, body %d: %s", i, stub.body(i))
		}
	}
}

// TestProbeModelsPickerAndFilter is the spec's picker lines: the probe's
// union is listed per endpoint (labeled by endpoint), an unreachable
// endpoint is loud in the picker while the others are still listed, and
// the env model list is a filter when set.
func TestProbeModelsPickerAndFilter(t *testing.T) {
	stub := newModelsStub(t, "beta", "alpha")
	unreachable := "http://127.0.0.1:1/v1"
	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"alpha"} // the filter: beta is probed but not allowed
	})
	h.srv.keychain = fk

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "probed", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, ep)
	}
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "down", "base_url": unreachable,
	})
	if code != http.StatusCreated {
		t.Fatalf("create unreachable: status = %d", code)
	}

	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if code != http.StatusOK || len(list) != 2 {
		t.Fatalf("list: status = %d, list = %v", code, list)
	}
	byName := map[string]map[string]any{}
	for _, e := range list {
		byName[str(e, "name")] = e
	}
	probed, ok := byName["probed"]
	if !ok {
		t.Fatalf("the probed endpoint is missing from the list: %v", list)
	}
	models, _ := probed["models"].([]any)
	if len(models) != 1 || fmt.Sprint(models[0]) != "alpha" {
		t.Fatalf("probed models = %v, want [alpha] (the env list filters the probe)", models)
	}
	down, ok := byName["down"]
	if !ok {
		t.Fatalf("the unreachable endpoint must still be listed: %v", list)
	}
	if str(down, "probe_error") == "" {
		t.Fatalf("the unreachable endpoint must be loud in the picker: %v", down)
	}

	// The refresh endpoint probes now and returns the picker's list:
	// the probe filtered by the env model list when set (the same list
	// the picker shows and model validation checks).
	code, body := h.reqJSON(http.MethodGet, "/api/v1/endpoints/"+str(ep, "id")+"/models", nil)
	if code != http.StatusOK {
		t.Fatalf("refresh: status = %d, body = %v", code, body)
	}
	filtered, _ := body["models"].([]any)
	if len(filtered) != 1 || fmt.Sprint(filtered[0]) != "alpha" {
		t.Fatalf("refresh models = %v, want [alpha] (filtered)", filtered)
	}

	// The unreachable refresh is a loud 502 naming the failure.
	for _, e := range list {
		if str(e, "name") == "down" {
			code, body = h.reqJSON(http.MethodGet, "/api/v1/endpoints/"+str(e, "id")+"/models", nil)
			if code != http.StatusBadGateway {
				t.Fatalf("unreachable refresh: status = %d, body = %v", code, body)
			}
			if str(body, "error") == "" {
				t.Fatalf("the 502 must name the failure: %v", body)
			}
		}
	}
}

// TestModelAllowedByProbe is the spec's "if empty, the probe is the list":
// with no env model list, a probed model runs and a name the probe did not
// return is a 400 naming the list — never a silent fallback.
func TestModelAllowedByProbe(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "alpha", "beta")
	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.Models = nil // no env list: the probe is the list
		c.DefaultModel = "alpha"
	})
	h.srv.keychain = fk

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "probed", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, ep)
	}

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	// Point the thread at the endpoint; the default model (alpha) is in
	// the probe, so the turn runs.
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"endpoint_id": str(ep, "id")})
	if code != http.StatusOK {
		t.Fatalf("patch endpoint: status = %d", code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	// A name the probe did not return is a 400 naming the list.
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "gamma"})
	if code != http.StatusBadRequest {
		t.Fatalf("patch gamma: status = %d, body = %v", code, body)
	}
	if !strings.Contains(str(body, "error"), "alpha") || !strings.Contains(str(body, "error"), "beta") {
		t.Fatalf("the 400 must name the probed list: %v", body)
	}
}

// TestEndpointProbeRecoveryClearsStartupError verifies that when an endpoint is
// unreachable at startup (e.g. a co-located LiteLLM container still booting
// after a host reboot), the background recovery loop retries it and clears
// probe_error once /v1/models comes up.
func TestEndpointProbeRecoveryClearsStartupError(t *testing.T) {
	var ready atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if !ready.Load() {
			http.Error(w, "starting up", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"worker"},{"id":"fast"}]}`))
	}))
	defer ts.Close()

	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = ts.URL + "/v1"
		c.Models = nil
	})
	h.srv.keychain = &fakeKeychain{}
	h.srv.migrateDefaultEndpoint()
	h.srv.probeAllEndpoints(context.Background())

	// Initially the startup probe recorded a failure.
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
	if code != http.StatusOK || len(list) != 1 {
		t.Fatalf("initial list: status=%d len=%d", code, len(list))
	}
	if str(list[0], "probe_error") == "" {
		t.Fatalf("expected initial probe_error before upstream comes up, got %v", list[0])
	}

	h.srv.startEndpointProbeRecovery(20 * time.Millisecond)

	// Bring the upstream /v1/models endpoint up; recovery must clear probe_error.
	ready.Store(true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, list = h.reqJSONArray(http.MethodGet, "/api/v1/endpoints")
		if code == http.StatusOK && len(list) == 1 && str(list[0], "probe_error") == "" {
			models, _ := list[0]["models"].([]any)
			if len(models) == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("endpoint probe did not recover in time; last view=%v", list)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// An endpoint that stays down is retried at the last backoff interval, and
// that steady state is logged once per failure episode: not once per retry
// (which would fill the log), and not never (a silent retry).
func TestEndpointProbeRecoveryAnnouncesSteadyFailureOnce(t *testing.T) {
	var probes atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = ts.URL + "/v1"
		c.Models = nil
	})
	h.srv.keychain = &fakeKeychain{}
	h.srv.migrateDefaultEndpoint()
	h.srv.probeAllEndpoints(context.Background())
	startup := probes.Load()

	h.srv.startEndpointProbeRecovery(5*time.Millisecond, 10*time.Millisecond)

	// Let the loop run well past the end of its backoff.
	deadline := time.Now().Add(3 * time.Second)
	for probes.Load() < startup+6 {
		if time.Now().After(deadline) {
			t.Fatalf("recovery made %d retries in 3s, want at least 6", probes.Load()-startup)
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := eventsOfKind(h.srv, "endpoint.probe_still_failing")
	if len(got) != 1 {
		t.Fatalf("endpoint.probe_still_failing events = %d after %d retries, want exactly 1", len(got), probes.Load()-startup)
	}
	if n := len(eventsOfKind(h.srv, "endpoint.probe_recovered")); n != 0 {
		t.Fatalf("endpoint.probe_recovered events = %d for an endpoint that never came up", n)
	}
}

// TestEndpointGeminiOpenAICompatBase verifies Google Gemini's OpenAI-compatible
// base URL shape (.../v1beta/openai): model discovery hits .../v1beta/openai/models
// and turns hit .../v1beta/openai/chat/completions (never inserting an extra /v1).
func TestEndpointGeminiOpenAICompatBase(t *testing.T) {
	repo := newCommittedRepo(t)
	var mu sync.Mutex
	var gotModelAuth, gotChatAuth, gotChatPath string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/openai/models":
			mu.Lock()
			gotModelAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gemini-2.5-flash"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/openai/chat/completions":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotChatAuth = r.Header.Get("Authorization")
			gotChatPath = r.URL.Path
			mu.Unlock()
			if strings.Contains(string(body), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello from gemini\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			} else {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello from gemini"}}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer stub.Close()

	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = "gemini-2.5-flash"
	})
	h.srv.keychain = fk

	const geminiKey = "test-gemini-placeholder-key"
	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name":     "Google Gemini",
		"base_url": stub.URL + "/v1beta/openai",
		"api_key":  geminiKey,
	})
	if code != http.StatusCreated {
		t.Fatalf("create gemini endpoint: status = %d, body = %v", code, ep)
	}
	models, _ := ep["models"].([]any)
	if len(models) != 1 || fmt.Sprint(models[0]) != "gemini-2.5-flash" {
		t.Fatalf("gemini models = %v, want [gemini-2.5-flash]", models)
	}

	// Explicit refresh hits /v1beta/openai/models with Bearer key.
	code, refresh := h.reqJSON(http.MethodGet, "/api/v1/endpoints/"+str(ep, "id")+"/models", nil)
	if code != http.StatusOK {
		t.Fatalf("refresh gemini models: status = %d, body = %v", code, refresh)
	}

	// A turn against this endpoint hits /v1beta/openai/chat/completions with Bearer key.
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"endpoint_id": str(ep, "id")})
	if code != http.StatusOK {
		t.Fatalf("patch endpoint: status = %d", code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("post message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" {
		t.Fatalf("gemini turn status = %v, want finished", done)
	}
	if !strings.Contains(str(done, "final_content"), "hello from gemini") {
		t.Fatalf("gemini turn final_content = %q, want hello from gemini", str(done, "final_content"))
	}

	mu.Lock()
	defer mu.Unlock()
	if gotModelAuth != "Bearer "+geminiKey {
		t.Fatalf("models probe Authorization = %q, want Bearer %s", gotModelAuth, geminiKey)
	}
	if gotChatPath != "/v1beta/openai/chat/completions" {
		t.Fatalf("chat path = %q, want /v1beta/openai/chat/completions", gotChatPath)
	}
	if gotChatAuth != "Bearer "+geminiKey {
		t.Fatalf("chat Authorization = %q, want Bearer %s", gotChatAuth, geminiKey)
	}
}

// TestEndpointsMultiUserOwnerSetupCookieAndCSRF verifies that a freshly created
// owner (POST /api/v1/auth/setup -> wb_muser + wb_mcsrf cookies) can immediately
// call POST /api/v1/endpoints and GET /api/v1/endpoints/{id}/models with zero
// 401/403 friction, while unauthenticated and missing-CSRF calls remain blocked.
func TestEndpointsMultiUserOwnerSetupCookieAndCSRF(t *testing.T) {
	stub := newModelsStub(t, "gpt-4o-mini", "gpt-4o")
	h := newTestServerWith(t, func(c *Config) {
		c.SecretKey = "unit-test-multiuser-endpoints-secret"
		c.Models = nil
	})

	// 1. Pre-setup unauthenticated POST /api/v1/endpoints is rejected with 401.
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/endpoints", strings.NewReader(`{"name":"OpenAI","base_url":"`+stub.base()+`/v1","api_key":"test-openai-key"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("unauthed POST endpoints: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed POST endpoints = %d, want 401", resp.StatusCode)
	}

	// 2. First-run owner setup sets wb_muser + wb_mcsrf cookies.
	setupReq, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/setup", strings.NewReader(`{"username":"owner","password":"correct-horse-battery"}`))
	if err != nil {
		t.Fatalf("setup request: %v", err)
	}
	setupResp, err := h.ts.Client().Do(setupReq)
	if err != nil {
		t.Fatalf("POST auth/setup: %v", err)
	}
	_ = setupResp.Body.Close()
	if setupResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST auth/setup = %d, want 201", setupResp.StatusCode)
	}
	var sessionCookie, csrfCookie *http.Cookie
	for _, c := range setupResp.Cookies() {
		switch c.Name {
		case multiUserSessionCookieName:
			sessionCookie = c
		case multiUserCSRFCookieName:
			csrfCookie = c
		}
	}
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatalf("auth/setup did not issue wb_muser + wb_mcsrf cookies: %+v", setupResp.Cookies())
	}

	// 3. Missing X-CSRF-Token on POST /api/v1/endpoints is rejected with 403.
	noCSRFReq, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/endpoints", strings.NewReader(`{"name":"OpenAI","base_url":"`+stub.base()+`/v1","api_key":"test-openai-key"}`))
	noCSRFReq.AddCookie(sessionCookie)
	noCSRFResp, err := h.ts.Client().Do(noCSRFReq)
	if err != nil {
		t.Fatalf("no-csrf POST endpoints: %v", err)
	}
	_ = noCSRFResp.Body.Close()
	if noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-csrf POST endpoints = %d, want 403", noCSRFResp.StatusCode)
	}

	// 4. Owner with wb_muser cookie + X-CSRF-Token immediately creates endpoint (201).
	createReq, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/endpoints", strings.NewReader(`{"name":"OpenAI","base_url":"`+stub.base()+`/v1","api_key":"test-openai-key"}`))
	createReq.AddCookie(sessionCookie)
	createReq.Header.Set("X-CSRF-Token", csrfCookie.Value)
	createResp, err := h.ts.Client().Do(createReq)
	if err != nil {
		t.Fatalf("POST endpoints: %v", err)
	}
	createRaw, _ := io.ReadAll(createResp.Body)
	_ = createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST endpoints = %d, body = %s", createResp.StatusCode, string(createRaw))
	}
	var created struct {
		ID     string   `json:"id"`
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatalf("decode created endpoint: %v", err)
	}
	if created.ID == "" || len(created.Models) != 2 {
		t.Fatalf("created endpoint = %+v, want id + 2 probed models", created)
	}

	// 5. Owner immediately calls GET /api/v1/endpoints/{id}/models (200).
	modelsReq, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/endpoints/"+created.ID+"/models", nil)
	modelsReq.AddCookie(sessionCookie)
	modelsResp, err := h.ts.Client().Do(modelsReq)
	if err != nil {
		t.Fatalf("GET endpoint models: %v", err)
	}
	modelsRaw, _ := io.ReadAll(modelsResp.Body)
	_ = modelsResp.Body.Close()
	if modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET endpoint models = %d, body = %s", modelsResp.StatusCode, string(modelsRaw))
	}
	var modelsOut struct {
		EndpointID string   `json:"endpoint_id"`
		Models     []string `json:"models"`
	}
	if err := json.Unmarshal(modelsRaw, &modelsOut); err != nil {
		t.Fatalf("decode models response: %v", err)
	}
	if modelsOut.EndpointID != created.ID || len(modelsOut.Models) != 2 {
		t.Fatalf("models response = %+v, want endpoint_id=%s with 2 models", modelsOut, created.ID)
	}
}

// TestDefaultEndpointForFallbackPrecedence verifies the fallback preference
// rules: healthy "default" (case-insensitive) > most recently probed healthy
// endpoint (first healthy on tie) > legacy unprobed/errored fallback.
func TestDefaultEndpointForFallbackPrecedence(t *testing.T) {
	stubA := newModelsStub(t, "model-a")
	stubB := newModelsStub(t, "model-b")
	stubDef := newModelsStub(t, "model-def")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = ""
	})

	// 1. Only broken endpoints: preserves legacy fallback (default row, else first live).
	code, epBroken := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "broken", "base_url": "http://127.0.0.1:1/v1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create broken: %d %v", code, epBroken)
	}
	if got := h.srv.defaultEndpointForFallback(); got == nil || got.ID != str(epBroken, "id") {
		t.Fatalf("fallback with only broken endpoint = %v, want %s", got, str(epBroken, "id"))
	}

	// 2. Add healthy A: beats broken.
	code, epA := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "provider-a", "base_url": stubA.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create A: %d %v", code, epA)
	}
	if got := h.srv.defaultEndpointForFallback(); got == nil || got.ID != str(epA, "id") {
		t.Fatalf("fallback with healthy A = %v, want %s", got, str(epA, "id"))
	}

	// 3. Add healthy B (probed more recently than A): most recently probed healthy wins.
	code, epB := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "provider-b", "base_url": stubB.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create B: %d %v", code, epB)
	}
	if got := h.srv.defaultEndpointForFallback(); got == nil || got.ID != str(epB, "id") {
		t.Fatalf("fallback with more-recent healthy B = %v, want %s", got, str(epB, "id"))
	}

	// 4. Add healthy "Default" (case-insensitive): healthy default always wins.
	code, epDef := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "Default", "base_url": stubDef.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create Default: %d %v", code, epDef)
	}
	if got := h.srv.defaultEndpointForFallback(); got == nil || got.ID != str(epDef, "id") {
		t.Fatalf("fallback with healthy Default = %v, want %s", got, str(epDef, "id"))
	}

	// 5. Chat-capable healthy endpoint must outrank embedding-only healthy endpoints,
	//    even when the embedding-only endpoint is named "default" or probed more recently.
	embedStub := newModelsStub(t, "nomic-embed-text")
	chatStub := newModelsStub(t, "gpt-4o-mini")
	h2 := newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = ""
	})
	code, epEmbedDef := h2.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "default", "base_url": embedStub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create embed default: %d %v", code, epEmbedDef)
	}
	code, epChat := h2.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "OpenAI", "base_url": chatStub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create chat endpoint: %d %v", code, epChat)
	}
	// Re-probe embedding-only endpoint so it is BOTH named "default" AND more recently probed.
	code, _ = h2.reqJSON(http.MethodGet, "/api/v1/endpoints/"+str(epEmbedDef, "id")+"/models", nil)
	if code != http.StatusOK {
		t.Fatalf("re-probe embed default: %d", code)
	}
	if got := h2.srv.defaultEndpointForFallback(); got == nil || got.ID != str(epChat, "id") {
		t.Fatalf("chat-capable endpoint must outrank embedding-only default/recent endpoint: got %v, want %s", got, str(epChat, "id"))
	}
}

// TestPostEndpointTestCompletion exercises POST /api/v1/endpoints/{id}/test:
//   - Create/save NEVER auto-calls /chat/completions.
//   - Empty body defaults to pickBestChatModel (skipping embedding/bge models),
//     sends max_tokens=16 and "Reply with ok.", and returns ok/model/reply/latency_ms.
//   - Explicit {"model": "..."} override uses that model.
//   - Upstream errors return ok=false with error without leaking the API key.
//   - Unknown / archived / invalid JSON return 404 / 409 / 400.
func TestPostEndpointTestCompletion(t *testing.T) {
	const apiKey = "SENTINEL-TEST-ENDPOINT-KEY-7781"
	var mu sync.Mutex
	var failUpstream bool
	var customReplyJSON string
	var gotBodies []map[string]any
	var gotAuth string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"bge-large-en"},{"id":"text-embedding-3-small"},{"id":"gpt-4o-mini"},{"id":"gpt-4o"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			mu.Lock()
			fail := failUpstream
			replyJSON := customReplyJSON
			gotAuth = r.Header.Get("Authorization")
			mu.Unlock()
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotBodies = append(gotBodies, body)
			mu.Unlock()
			if fail {
				http.Error(w, "upstream overloaded", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if replyJSON != "" {
				_, _ = w.Write([]byte(replyJSON))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer stub.Close()

	fk := &fakeKeychain{}
	h := newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = ""
	})
	h.srv.keychain = fk

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "OpenAI", "base_url": stub.URL + "/v1", "api_key": apiKey,
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}
	id := str(ep, "id")

	// Saving an endpoint must NEVER auto-call /chat/completions.
	mu.Lock()
	if len(gotBodies) != 0 {
		t.Fatalf("POST /api/v1/endpoints must not auto-call chat/completions, saw %d calls", len(gotBodies))
	}
	mu.Unlock()

	// 1. Explicit test with empty body picks first chat-capable model ("gpt-4o", sorted before "gpt-4o-mini", skipping bge/embed).
	code, res := h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", nil)
	if code != http.StatusOK {
		t.Fatalf("POST test (empty body): status = %d, body = %v", code, res)
	}
	if okVal, _ := res["ok"].(bool); !okVal {
		t.Fatalf("POST test ok = false, body = %v", res)
	}
	if str(res, "model") != "gpt-4o" {
		t.Fatalf("POST test model = %q, want gpt-4o (skipping bge-large-en & text-embedding-3-small)", str(res, "model"))
	}
	if str(res, "reply") != "ok" {
		t.Fatalf("POST test reply = %q, want ok", str(res, "reply"))
	}
	if _, hasLatency := res["latency_ms"]; !hasLatency {
		t.Fatalf("POST test response missing latency_ms: %v", res)
	}

	mu.Lock()
	if gotAuth != "Bearer "+apiKey {
		t.Fatalf("test completion Authorization = %q, want Bearer key", gotAuth)
	}
	if len(gotBodies) != 1 {
		t.Fatalf("expected 1 completion call, got %d", len(gotBodies))
	}
	if maxTok, _ := gotBodies[0]["max_tokens"].(float64); int(maxTok) != 16 {
		t.Fatalf("max_tokens = %v, want 16", gotBodies[0]["max_tokens"])
	}
	mu.Unlock()

	// 2. Explicit {"model": "gpt-4o-mini"} override is honored.
	code, res = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", map[string]any{"model": "gpt-4o-mini"})
	if code != http.StatusOK || res["ok"] != true || str(res, "model") != "gpt-4o-mini" {
		t.Fatalf("POST test (explicit model): status = %d, body = %v", code, res)
	}

	// 2b. Empty completion content ({"choices":[{}]}) returns ok=false with clear diagnostic.
	mu.Lock()
	customReplyJSON = `{"choices":[{}]}`
	mu.Unlock()
	code, res = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", map[string]any{"model": "gpt-4o-mini"})
	if code != http.StatusOK {
		t.Fatalf("POST test (empty choices): status = %d, body = %v", code, res)
	}
	if okVal, _ := res["ok"].(bool); okVal {
		t.Fatalf("POST test expected ok=false for empty completion content, body = %v", res)
	}
	if !strings.Contains(str(res, "error"), "empty completion content") {
		t.Fatalf("POST test error = %q, want empty completion content diagnostic", str(res, "error"))
	}

	// 2c. Reasoning-only reply (e.g. Qwen3/Qwen4 thinking model with max_tokens=16) succeeds with non-empty reply.
	mu.Lock()
	customReplyJSON = `{"choices":[{"message":{"content":"","reasoning_content":"thinking..."}}]}`
	mu.Unlock()
	code, res = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", map[string]any{"model": "gpt-4o-mini"})
	if code != http.StatusOK {
		t.Fatalf("POST test (reasoning_content): status = %d, body = %v", code, res)
	}
	if okVal, _ := res["ok"].(bool); !okVal || str(res, "reply") != "thinking..." {
		t.Fatalf("POST test reasoning_content = %v, want ok=true and reply=\"thinking...\"", res)
	}

	// 2d. Alternate `reasoning` field also succeeds.
	mu.Lock()
	customReplyJSON = `{"choices":[{"message":{"content":"","reasoning":"step 1"}}]}`
	mu.Unlock()
	code, res = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", map[string]any{"model": "gpt-4o-mini"})
	if code != http.StatusOK {
		t.Fatalf("POST test (reasoning): status = %d, body = %v", code, res)
	}
	if okVal, _ := res["ok"].(bool); !okVal || str(res, "reply") != "step 1" {
		t.Fatalf("POST test reasoning = %v, want ok=true and reply=\"step 1\"", res)
	}
	mu.Lock()
	customReplyJSON = ""
	mu.Unlock()

	// 3. Upstream failure returns ok=false with error and never leaks the API key.
	mu.Lock()
	failUpstream = true
	mu.Unlock()
	code, res = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", map[string]any{"model": "gpt-4o-mini"})
	if code != http.StatusOK {
		t.Fatalf("POST test (upstream error): status = %d, body = %v", code, res)
	}
	if okVal, _ := res["ok"].(bool); okVal {
		t.Fatalf("POST test expected ok=false on upstream 503, body = %v", res)
	}
	if !strings.Contains(str(res, "error"), "503") {
		t.Fatalf("POST test error = %q, want 503 status detail", str(res, "error"))
	}
	if strings.Contains(fmt.Sprint(res), apiKey) {
		t.Fatalf("POST test response leaked API key: %v", res)
	}

	// 4. Unknown endpoint -> 404; archived endpoint -> 409.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/endpoints/ep_missing/test", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown endpoint test: status = %d, want 404", code)
	}
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/endpoints/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("archive endpoint: status = %d", code)
	}
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/endpoints/"+id+"/test", nil)
	if code != http.StatusConflict {
		t.Fatalf("archived endpoint test: status = %d, want 409", code)
	}
}
