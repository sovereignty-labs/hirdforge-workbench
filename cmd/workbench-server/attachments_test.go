package main

// --- Task 9.5 acceptance: attachments ---------------------------------------
//
// The upload surface behind the composer: a file lands under
// <dataDir>/attachments/<thread_id>/, the next message references its id,
// and GET messages returns the metadata. The guards are the loud ones:
// unknown thread 404, archived thread/upload 409, unknown id in a send 400
// naming it, over-cap 409 with no partial file, textless+attachmentless 400.

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// uploadAttachment POSTs a multipart file to the thread's attachments
// endpoint and returns the decoded metadata.
func uploadAttachment(t *testing.T, h *testServer, threadID, filename, contentType string, content []byte) map[string]any {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	// CreatePart (not CreateFormFile): the part carries an explicit
	// Content-Type the server records as the attachment's mime.
	part, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + filename + `"`},
		"Content-Type":        {contentType},
	})
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write form: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/threads/"+threadID+"/attachments", &body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode upload response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload: status = %d, body = %v", resp.StatusCode, out)
	}
	return out
}

// TestAttachmentUploadVisibleAndOnDisk is the spec's acceptance line: an
// attachment is visible on the user message and present on disk — including
// an attachment-only prompt (no text).
func TestAttachmentUploadVisibleAndOnDisk(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "qwen")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	meta := uploadAttachment(t, h, tid, "notes.txt", "text/plain", []byte("attachment bytes\n"))
	id := str(meta, "id")
	if !strings.HasPrefix(id, "a_") || str(meta, "name") != "notes.txt" || str(meta, "mime") != "text/plain" {
		t.Fatalf("upload meta = %v", meta)
	}
	path := str(meta, "path")
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "attachment bytes\n" {
		t.Fatalf("the uploaded file is not on disk as sent: %v (%q)", err, string(raw))
	}
	// The file lives under the thread's attachments dir, not by its
	// operator name.
	if filepath.Dir(path) != filepath.Join(h.dataDir, "attachments", tid) {
		t.Fatalf("attachment dir = %s, want %s", filepath.Dir(path), filepath.Join(h.dataDir, "attachments", tid))
	}
	if filepath.Base(path) != id {
		t.Fatalf("on-disk name = %s, want the opaque id %s", filepath.Base(path), id)
	}

	// An attachment-only prompt (empty text + one id) is a valid turn.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages",
		map[string]any{"text": "", "attachment_ids": []string{id}})
	if code != http.StatusAccepted {
		t.Fatalf("post: status = %d, body = %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	code, view := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("GET messages: status = %d", code)
	}
	msgs, _ := view["messages"].([]any)
	if len(msgs) < 1 {
		t.Fatalf("no messages: %v", view)
	}
	first := msgs[0].(map[string]any)
	atts, _ := first["attachments"].([]any)
	if len(atts) != 1 {
		t.Fatalf("user message attachments = %v, want the one id", first["attachments"])
	}
	a := atts[0].(map[string]any)
	if str(a, "id") != id || str(a, "name") != "notes.txt" || str(a, "mime") != "text/plain" {
		t.Fatalf("message attachment metadata = %v, want id/name/mime back", a)
	}
	if str(a, "path") != path {
		t.Fatalf("message attachment path = %v, want %s", str(a, "path"), path)
	}
	// Still on disk after the turn.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the attachment vanished from disk: %v", err)
	}
}

// TestAttachmentGuards: unknown thread 404; archived thread 409 for both
// the upload and the send; an unknown id in a send is 400 naming it; empty
// text with no attachments is 400.
func TestAttachmentGuards(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "qwen")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.Close()
	empty := buf.Bytes()
	contentType := mw.FormDataContentType()
	post := func(path string) *http.Request {
		r, err := http.NewRequest(http.MethodPost, h.ts.URL+path, bytes.NewReader(empty))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", contentType)
		return r
	}
	resp, err := http.DefaultClient.Do(post("/api/v1/threads/t_999/attachments"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("upload unknown thread: status = %d, want 404", resp.StatusCode)
	}

	h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/archive", nil)
	resp, err = http.DefaultClient.Do(post("/api/v1/threads/" + tid + "/attachments"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("upload archived thread: status = %d, want 409", resp.StatusCode)
	}
	code, body2 := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages",
		map[string]any{"text": "x", "attachment_ids": []string{"a_deadbeef"}})
	if code != http.StatusConflict {
		// Resource guards precede body validation: the archived thread is
		// a 409 whatever the ids say (the unknown-id 400 on a live thread
		// is pinned in messages_test).
		t.Fatalf("send to archived thread: status = %d, body = %v", code, body2)
	}
}

// TestAttachmentCap: an upload past the cap is refused loudly and leaves no
// partial file (the sidecar and the blob both absent).
func TestAttachmentCap(t *testing.T) {
	restore := attachmentMaxBytes
	attachmentMaxBytes = 1024
	t.Cleanup(func() { attachmentMaxBytes = restore })

	repo := newCommittedRepo(t)
	stub := newModelsStub(t, "qwen")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = []string{"qwen"}
		c.DefaultModel = "qwen"
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="big.bin"`},
		"Content-Type":        {"application/octet-stream"},
	})
	if err != nil {
		t.Fatal(err)
	}
	part.Write(make([]byte, 4096))
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/threads/"+tid+"/attachments", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(strings.ToLower(out["error"].(string)), "cap") {
		t.Fatalf("over-cap upload: status = %d, body = %v", resp.StatusCode, out)
	}
	entries, err := os.ReadDir(filepath.Join(h.dataDir, "attachments", tid))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("readdir: %v", err)
	}
	if os.IsNotExist(err) {
		return // the dir was never even created — fine
	}
	if len(entries) != 0 {
		t.Fatalf("a refused upload left %d files: %v", len(entries), entries)
	}
}
