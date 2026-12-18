package main

// Wave 2 security-hardening regression tests (Drill-Sergeant Audits #2 & #3
// P1 findings): attachment-id path traversal, thread-events WebSocket CSWSH,
// git base_ref flag injection, and unbounded JSON request bodies.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// --- Fix 1: attachment-id path traversal in resolveAttachments -------------

// TestResolveAttachmentsRejectsTraversalIds pins the allowlist gate: only
// ids matching ^[a-zA-Z0-9_-]+$ may name a file; traversal shapes are a
// loud 400 before filepath.Join ever runs.
func TestResolveAttachmentsRejectsTraversalIds(t *testing.T) {
	ts := newTestServerWith(t, nil)
	proj := ts.openProject(newCommittedRepo(t), nil)
	th := ts.createThread(str(proj, "id"), nil)

	bad := []string{
		"../../../etc/passwd",
		"a/b",
		"..\\..\\windows\\system32",
		"att\x00null",
		"",
		"has space",
		"dot.dot",
	}
	for _, id := range bad {
		if _, err := ts.srv.resolveAttachments(str(th, "id"), []string{id}); err == nil {
			t.Fatalf("resolveAttachments accepted %q, want rejection", id)
		}
	}

	// A valid id-shaped token that simply does not exist is still a clean
	// A valid id-shaped token that simply does not exist is still a clean
	// 400 (the gate lets it through to the read, not before).
	_, err := ts.srv.resolveAttachments(str(th, "id"), []string{"att_123-abc"})
	if err == nil {
		t.Fatal("resolveAttachments accepted missing id att_123-abc")
	}
	var invalid errInvalid
	if !errors.As(err, &invalid) {
		t.Fatalf("resolveAttachments error for valid id shape = %v (%T), want errInvalid", err, err)
	}
}

// --- Fix 2: thread-events WebSocket same-origin (CSWSH) ---------------------

// TestThreadEventsWSRejectsCrossOrigin pins that a browser page on another
// origin cannot hijack /api/v1/threads/{id}/events: the upgrade is refused
// with 403, while same-origin and Origin-less (non-browser) clients still
// connect.
func TestThreadEventsWSRejectsCrossOrigin(t *testing.T) {
	ts := newTestServerWith(t, nil)
	proj := ts.openProject(newCommittedRepo(t), nil)
	th := ts.createThread(str(proj, "id"), map[string]any{"title": "Security WS Thread"})
	tid := str(th, "id")

	wsURL := "ws" + strings.TrimPrefix(ts.ts.URL, "http") + "/api/v1/threads/" + tid + "/events"

	// 1. Cross-origin upgrade: 403, connection refused.
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{"https://evil.example"}})
	if err == nil {
		t.Fatal("expected cross-origin events WS dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin events WS, got resp=%+v err=%v", resp, err)
	}

	// 2. Same-origin upgrade: accepted.
	conn, resp2, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{ts.ts.URL}})
	if err != nil {
		t.Fatalf("same-origin events WS dial failed: resp=%+v err=%v", resp2, err)
	}
	conn.Close()

	// 3. No Origin header (CLI / test clients): accepted.
	conn, resp3, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("Origin-less events WS dial failed: resp=%+v err=%v", resp3, err)
	}
	conn.Close()
}

// --- Fix 3: git base_ref flag injection --------------------------------------

// TestCreateThreadRejectsFlagLikeBaseRef pins that a base_ref starting with
// "-" is rejected before git ever parses it as a flag.
func TestCreateThreadRejectsFlagLikeBaseRef(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	projID := str(proj, "id")

	for _, badRef := range []string{"--end-of-options", "-b", " --force"} {
		code, body := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
			"title": "Flag Injection Attempt",
			"workspace_strategy": map[string]any{
				"type":     "worktree",
				"base_ref": badRef,
			},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("base_ref %q: status = %d, want 400 (body=%+v)", badRef, code, body)
		}
	}

	// A legitimate ref-shaped value that does not exist is still a clean
	// rejection (400), not flag-injection confusion.
	code, _ := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+projID+"/threads", map[string]any{
		"title": "Missing Ref",
		"workspace_strategy": map[string]any{
			"type":     "worktree",
			"base_ref": "no-such-branch",
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("nonexistent base_ref: status = %d, want 400", code)
	}
}

// TestResolveBaseForWorktreeRejectsDashPrefix checks the guard at the
// function level too (the shared choke point for every worktree caller).
func TestResolveBaseForWorktreeRejectsDashPrefix(t *testing.T) {
	ts := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	_, _, err := ts.srv.resolveBaseForWorktree(context.Background(), repo, "--end-of-options", false)
	if err == nil {
		t.Fatal("resolveBaseForWorktree accepted '--end-of-options'")
	}
	var invalid errInvalid
	if !errors.As(err, &invalid) {
		t.Fatalf("resolveBaseForWorktree error = %v (%T), want errInvalid", err, err)
	}
}

// --- Fix 4: bounded JSON request bodies --------------------------------------

// TestOversizedJSONBodyRejected pins the 4 MiB cap on project and thread
// create: an oversized body is a clean 413, never a decode that eats memory.
func TestOversizedJSONBodyRejected(t *testing.T) {
	ts := newTestServerWith(t, nil)

	// Valid JSON shapes whose string value is far past the cap: decoding
	// must hit http.MaxBytesReader before finishing, and the handler must
	// answer a clean 413.
	oversized := []byte(fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("x", maxJSONBodyBytes)))

	// POST /api/v1/projects with an oversized JSON body.
	req, err := http.NewRequest(http.MethodPost, ts.ts.URL+"/api/v1/projects", bytes.NewReader(oversized))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("project create: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized project body: status = %d, want 413", resp.StatusCode)
	}

	proj := ts.openProject(newCommittedRepo(t), nil)
	projID := str(proj, "id")

	oversizedThread := []byte(fmt.Sprintf(`{"title":"%s"}`, strings.Repeat("x", maxJSONBodyBytes)))

	// POST /api/v1/projects/{id}/threads with an oversized JSON body.
	req, err = http.NewRequest(http.MethodPost, ts.ts.URL+"/api/v1/projects/"+projID+"/threads", bytes.NewReader(oversizedThread))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = ts.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("thread create: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized thread body: status = %d, want 413", resp.StatusCode)
	}
}
