package main

// Task 9.5 — attachments: the upload surface behind the composer.
//
// A file is uploaded to POST /api/v1/threads/{id}/attachments (multipart,
// field "file"), lands under <dataDir>/attachments/<thread_id>/ as an
// opaque id, and its metadata is recorded in a sidecar. The NEXT message
// references the id; the message row carries [{id,name,mime,path}] (the
// Task 9.2 attachments_json shape). The upload is the thread's: ids from
// another thread are unknown here and name nothing.
//
// A file that was uploaded but never sent stays on disk (garbage collection
// of abandoned uploads is not this surface's problem — the dataDir is the
// operator's). The blob is written only under the thread's directory: the
// operator's filename is metadata, never a path.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// reAttachmentID is the strict allowlist every send-time attachment id must
// match before it can name a file (same shape as reSafePreviewID in
// artifacts.go): only letters, digits, underscore, and dash. Anything else
// (path separators, "..", null bytes, whitespace-padded junk) is rejected
// before it ever reaches filepath.Join — the id can never become a path.
var reAttachmentID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// attachmentMaxBytes caps one upload; past it the request is a loud 413.
// A var so tests can shrink it.
var attachmentMaxBytes int64 = 32 << 20

type attachmentMeta struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Path string `json:"path"`
}

// attachmentsDir is the thread's attachment directory (created 0700,
// matching the dataDir posture — the bytes are the operator's).
func (s *Server) attachmentsDir(threadID string) string {
	return filepath.Join(s.dataDir, "attachments", threadID)
}

// newAttachmentID mints a_ + 16 hex (process-independent: uploads and
// messages are durable, so the store's process-scoped seq is the wrong
// source for a filename).
func newAttachmentID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "a_" + hex.EncodeToString(b[:]), nil
}

// resolveAttachments maps the send-time attachment_ids to their recorded
// metadata (Task 9.2 shape). An id that is not one of this thread's
// uploads is a loud 400 naming it — never a silently dropped reference.
func (s *Server) resolveAttachments(threadID string, ids []string) ([]attachmentMeta, error) {
	dir := s.attachmentsDir(threadID)
	out := make([]attachmentMeta, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, errInvalid("attachment_ids must not contain an empty id")
		}
		// Path-traversal gate: the id is an opaque token, never a path.
		// Only the strict allowlist may name a file; "..", "/", "\",
		// null bytes, and anything else is a loud 400 before filepath.Join.
		if !reAttachmentID.MatchString(id) {
			return nil, errInvalid("invalid attachment id " + id + ": must match ^[a-zA-Z0-9_-]+$")
		}
		raw, err := os.ReadFile(filepath.Join(dir, id+".json"))
		if err != nil {
			return nil, errInvalid("unknown attachment " + id + " for thread " + threadID)
		}
		var m attachmentMeta
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, errInvalid("attachment " + id + " metadata is unreadable: " + err.Error())
		}
		out = append(out, m)
	}
	return out, nil
}

// handleUploadAttachment serves POST /api/v1/threads/{id}/attachments:
// one multipart file → 200 {id, name, mime, path}. The thread must exist
// and be live (404/409) — an upload to a dead thread is refused, never
// quietly accepted into a void. Past the size cap the request is a loud
// 413 and no file remains.
func (s *Server) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	if th.ArchivedAt != nil {
		mapAPIError(w, errConflict("thread "+threadID+" is archived: no uploads"))
		return
	}
	// Parse up to the cap plus one byte: the byte past the cap is the
	// evidence the upload is over-limit (a larger file is never silently
	// truncated).
	if err := r.ParseMultipartForm(attachmentMaxBytes + 1); err != nil {
		mapAPIError(w, errInvalid("multipart form required (field \"file\"): "+err.Error()))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		mapAPIError(w, errInvalid(`attachment upload requires the multipart field "file"`))
		return
	}
	defer file.Close()
	if header.Size > attachmentMaxBytes {
		mapAPIError(w, errConflict(fmt.Sprintf("attachment is %d bytes, over the %d-byte cap", header.Size, attachmentMaxBytes)))
		return
	}
	id, err := newAttachmentID()
	if err != nil {
		mapAPIError(w, errInternal("could not mint an attachment id: "+err.Error()))
		return
	}
	dir := s.attachmentsDir(threadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		mapAPIError(w, errInternal("could not create the attachments dir: "+err.Error()))
		return
	}
	path := filepath.Join(dir, id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		mapAPIError(w, errInternal("could not create the attachment file: "+err.Error()))
		return
	}
	written, err := io.Copy(f, io.LimitReader(file, attachmentMaxBytes+1))
	closeErr := f.Close()
	if err == nil && written > attachmentMaxBytes {
		err = fmt.Errorf("attachment is over the %d-byte cap", attachmentMaxBytes)
	}
	if err == nil && closeErr != nil {
		err = closeErr
	}
	if err != nil {
		// No partial file survives a failed upload.
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			s.event("attachment.cleanup_failed", eventRefs{threadID: threadID}, map[string]any{"error": rmErr.Error()})
		}
		mapAPIError(w, errInternal("could not write the attachment: "+err.Error()))
		return
	}
	meta := attachmentMeta{
		ID:   id,
		Name: filepath.Base(header.Filename), // the operator's name: metadata, never a path
		MIME: header.Header.Get("Content-Type"),
		Path: path,
	}
	if strings.TrimSpace(meta.Name) == "" || meta.Name == "." || meta.Name == string(filepath.Separator) {
		meta.Name = id // a nameless upload still names something in the transcript
	}
	if meta.MIME == "" {
		meta.MIME = "application/octet-stream"
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		mapAPIError(w, errInternal("could not record the attachment metadata: "+err.Error()))
		return
	}
	if err := os.WriteFile(path+".json", raw, 0o600); err != nil {
		mapAPIError(w, errInternal("could not write the attachment metadata: "+err.Error()))
		return
	}
	s.event("attachment.uploaded", eventRefs{threadID: threadID}, map[string]any{
		"attachment": id, "name": meta.Name, "mime": meta.MIME, "bytes": written,
	})
	writeJSON(w, http.StatusOK, meta)
}

// attachmentsJSON marshals the message-row shape ([{id,name,mime,path}]),
// or nil when the message carries no attachments (the column stays NULL).
func attachmentsJSON(atts []attachmentMeta) *string {
	if len(atts) == 0 {
		return nil
	}
	raw, err := json.Marshal(atts)
	if err != nil {
		return nil // unreachable: attachmentMeta always marshals
	}
	s := string(raw)
	return &s
}

// recordTurnUserMessage is the one place the turn's user message (with any
// attachment references) is recorded — called by startTurn after the turn
// row exists, so a failed write can roll the turn back (Task 9.3's
// no-residue rule).
func (s *Server) recordTurnUserMessage(threadID, turnID, text string, atts []attachmentMeta) error {
	_, err := s.store.CreateMessage(storepkg.Message{
		ThreadID:        threadID,
		TurnID:          turnID,
		Role:            "user",
		Text:            text,
		AttachmentsJSON: attachmentsJSON(atts),
	})
	return err
}
