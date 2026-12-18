package main

import (
	"net/http"
	"strings"
	"testing"
)

// threadTitle reads a thread's title back from the project's thread list.
func threadTitle(t *testing.T, h *testServer, pid, tid string) string {
	t.Helper()
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/projects/"+pid+"/threads")
	if code != http.StatusOK {
		t.Fatalf("list threads: status = %d", code)
	}
	for _, th := range list {
		if str(th, "id") == tid {
			return str(th, "title")
		}
	}
	t.Fatalf("thread %s not in list %v", tid, list)
	return ""
}

// TestThreadRenameValidation: PATCH title renames at once; an empty,
// multi-line, or oversized title is a loud 400 and the stored title is
// unchanged; the rename survives a restart.
func TestThreadRenameValidation(t *testing.T) {
	repo := newCommittedRepo(t)
	h := newTestServerWith(t, nil)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, nil)
	tid := str(th, "id")
	if got := str(th, "title"); got != "thread "+tid {
		t.Fatalf("default title = %q, want placeholder", got)
	}

	for _, bad := range []string{"   ", "two\nlines", strings.Repeat("x", threadTitleMax+1)} {
		code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"title": bad})
		if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "title") {
			t.Fatalf("title %q: status = %d, body = %v", bad, code, body)
		}
	}
	if got := threadTitle(t, h, pid, tid); got != "thread "+tid {
		t.Fatalf("title after refused patches = %q, want unchanged", got)
	}

	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"title": "  Retry audit  "})
	if code != http.StatusOK || str(body, "title") != "Retry audit" {
		t.Fatalf("rename: status = %d, body = %v", code, body)
	}
	waitForEvent(t, h, "thread.renamed")

	h2 := newTestServerWithDir(t, h.dataDir)
	if got := threadTitle(t, h2, pid, tid); got != "Retry audit" {
		t.Fatalf("title after restart = %q, want Retry audit", got)
	}
}

// TestFirstPromptTitlesThread: a thread still on its placeholder takes its
// title from the first prompt's first line; a later prompt does not
// retitle it, and an operator-chosen title is never replaced.
func TestFirstPromptTitlesThread(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0,
		scriptedReply{content: "one"},
		scriptedReply{content: "two"},
		scriptedReply{content: "three"},
	)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	tid := str(h.createThread(pid, nil), "id")
	_, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "\n  Fix the   flaky retry test\nwith details below"})
	waitTerminal(t, h, str(ses, "id"))
	if got := threadTitle(t, h, pid, tid); got != "Fix the flaky retry test" {
		t.Fatalf("auto title = %q", got)
	}
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "something else"})
	waitTerminal(t, h, str(ses, "id"))
	if got := threadTitle(t, h, pid, tid); got != "Fix the flaky retry test" {
		t.Fatalf("second prompt retitled the thread: %q", got)
	}

	named := str(h.createThread(pid, map[string]any{"title": "Mine"}), "id")
	_, ses = h.reqJSON(http.MethodPost, "/api/v1/threads/"+named+"/messages", map[string]any{"text": "do the thing"})
	waitTerminal(t, h, str(ses, "id"))
	if got := threadTitle(t, h, pid, named); got != "Mine" {
		t.Fatalf("operator title replaced: %q", got)
	}
}

func TestTitleFromPrompt(t *testing.T) {
	cases := map[string]string{
		"short":                     "short",
		"\n\n  spaced   out ":       "spaced out",
		strings.Repeat("word ", 30): strings.TrimSpace(strings.Repeat("word ", 12)) + "…",
		strings.Repeat("x", 80):     strings.Repeat("x", autoTitleLen) + "…",
		"   \n  ":                   "",
	}
	for in, want := range cases {
		if got := titleFromPrompt(in); got != want {
			t.Errorf("titleFromPrompt(%q) = %q, want %q", in, got, want)
		}
	}
}
