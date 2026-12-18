package main

// P15 (D45) — Visual Artifacts runtime: headless Chromium html_preview
// rendering (PNG + measured contentHeight + console capture + 20-preview
// retention), durable html_render persistence, and operator REST endpoints.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// Var so tests can override timeout or chrome resolution cleanly.
var (
	previewRenderTimeout = 15 * time.Second
	resolveChromeFn      = toolpkg.ResolveChrome
)

var reSafePreviewID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// visualArtifactView is the wire shape for GET /api/v1/threads/{id}/artifacts.
//
// NBR Phase 2 (Track N6): turn_id is omitempty — web/src only reads it through
// a truthiness check (ChatWorkspace.tsx `if (a.turn_id && turnIds.has(a.turn_id))`,
// App.tsx likewise), so an absent key behaves exactly like null there while
// dropping ~20 bytes per orphan artifact on this historically fat endpoint.
// session_id keeps its omitempty; every other key is consumed verbatim by the
// artifact list UI (id/title/height/thread_id for grouping, html_url fetched
// on open in DesignStudio.tsx, byte_length/created_at in api.ts contracts).
type visualArtifactView struct {
	ID         string  `json:"id"`
	ThreadID   string  `json:"thread_id"`
	TurnID     *string `json:"turn_id,omitempty"`
	SessionID  *string `json:"session_id,omitempty"`
	Title      string  `json:"title"`
	Height     int     `json:"height"`
	ByteLength int     `json:"byte_length"`
	CreatedAt  string  `json:"created_at"`
	HTMLURL    string  `json:"html_url"`
}

type previewConsoleEntry struct {
	Level string `json:"level"`
	Text  string `json:"text"`
}

type htmlPreviewResult struct {
	PreviewID      string                `json:"previewId"`
	Width          int                   `json:"width"`
	Appearance     string                `json:"appearance"`
	ContentHeight  int                   `json:"contentHeight"`
	ScreenshotPath string                `json:"screenshotPath"`
	ScreenshotURL  string                `json:"screenshotUrl"`
	Console        []previewConsoleEntry `json:"console"`
	Warnings       []string              `json:"warnings,omitempty"`
}

type htmlRenderResult struct {
	ArtifactID string   `json:"artifactId"`
	Title      string   `json:"title"`
	Height     int      `json:"height"`
	URL        string   `json:"url"`
	ByteLength int      `json:"byteLength"`
	Warnings   []string `json:"warnings,omitempty"`
}

func (s *Server) artifactsDir(threadID string) string {
	return filepath.Join(s.dataDir, "artifacts", threadID)
}

func (s *Server) artifactPreviewsDir(threadID string) string {
	return filepath.Join(s.artifactsDir(threadID), "previews")
}

func (s *Server) allowedArtifactImageRoots(th storepkg.Thread) []string {
	var roots []string
	if strings.TrimSpace(th.WorktreePath) != "" {
		roots = append(roots, th.WorktreePath)
	}
	roots = append(roots, s.attachmentsDir(th.ID))
	return roots
}

func toVisualArtifactView(a storepkg.VisualArtifact) visualArtifactView {
	return visualArtifactView{
		ID:         a.ID,
		ThreadID:   a.ThreadID,
		TurnID:     a.TurnID,
		SessionID:  a.SessionID,
		Title:      a.Title,
		Height:     a.Height,
		ByteLength: a.ByteLength,
		CreatedAt:  a.CreatedAt,
		HTMLURL:    fmt.Sprintf("/api/v1/threads/%s/artifacts/%s/html", a.ThreadID, a.ID),
	}
}

func newPreviewID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "vp_" + hex.EncodeToString(b[:]), nil
}

// renderHTMLPreview validates and prepares the HTML document, renders it in an
// ephemeral headless Chromium instance via chromedp (strict 15s timeout),
// captures console output + measured contentHeight + PNG screenshot, persists
// the PNG under <dataDir>/artifacts/<thread_id>/previews/, and evicts old
// previews beyond D45 §7.6's 20-preview cap.
func (s *Server) renderHTMLPreview(ctx context.Context, threadID, rawHTML string, width int, appearance string) (htmlPreviewResult, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return htmlPreviewResult{}, errNotFound("thread " + threadID)
	}
	if width == 0 {
		width = previewDefaultWidth
	}
	if width < previewMinWidth || width > previewMaxWidth {
		return htmlPreviewResult{}, errInvalid(fmt.Sprintf("width must be between %d and %d (got %d)", previewMinWidth, previewMaxWidth, width))
	}
	appearance = strings.ToLower(strings.TrimSpace(appearance))
	if appearance == "" {
		appearance = "dark"
	}
	if appearance != "dark" && appearance != "light" {
		return htmlPreviewResult{}, errInvalid(fmt.Sprintf("appearance must be \"dark\" or \"light\" (got %q)", appearance))
	}

	prepared, warnings, err := prepareArtifactHTML(rawHTML, appearance, s.allowedArtifactImageRoots(th), true)
	if err != nil {
		return htmlPreviewResult{}, err
	}

	chromePath, err := resolveChromeFn()
	if err != nil {
		return htmlPreviewResult{}, errUnavailable("html_preview unavailable: " + err.Error())
	}

	pngBytes, contentHeight, consoleEntries, err := captureHTMLWithChromium(ctx, chromePath, prepared, width)
	if err != nil {
		return htmlPreviewResult{}, errUnavailable("html_preview render failed: " + err.Error())
	}

	previewID, err := newPreviewID()
	if err != nil {
		return htmlPreviewResult{}, errInternal("mint preview id: " + err.Error())
	}
	previewsDir := s.artifactPreviewsDir(threadID)
	if err := os.MkdirAll(previewsDir, 0o700); err != nil {
		return htmlPreviewResult{}, errInternal("create previews dir: " + err.Error())
	}
	filename := "preview_" + previewID + ".png"
	fullPath := filepath.Join(previewsDir, filename)
	if err := os.WriteFile(fullPath, pngBytes, 0o600); err != nil {
		return htmlPreviewResult{}, errInternal("write preview png: " + err.Error())
	}
	pruneOldPreviews(previewsDir, previewMaxRetention)

	return htmlPreviewResult{
		PreviewID:      previewID,
		Width:          width,
		Appearance:     appearance,
		ContentHeight:  contentHeight,
		ScreenshotPath: fullPath,
		ScreenshotURL:  fmt.Sprintf("/api/v1/threads/%s/artifacts/previews/%s.png", threadID, previewID),
		Console:        consoleEntries,
		Warnings:       warnings,
	}, nil
}

// captureHTMLWithChromium launches an ephemeral headless Chromium page, loads
// preparedHTML via Page.setDocumentContent, captures console + exception events,
// measures documentElement.scrollHeight, and returns a PNG screenshot clipped
// to min(max(contentHeight, 80), 2000) CSS pixels.
func captureHTMLWithChromium(parentCtx context.Context, chromePath, preparedHTML string, width int) ([]byte, int, []previewConsoleEntry, error) {
	profile, err := os.MkdirTemp("", "workbench-artifact-preview-")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create temp profile: %w", err)
	}
	defer os.RemoveAll(profile)

	runCtx, cancel := context.WithTimeout(parentCtx, previewRenderTimeout)
	defer cancel()

	allocCtx, allocCancel := chromedp.NewExecAllocator(runCtx,
		chromedp.ExecPath(chromePath),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.WindowSize(width, artifactMinHeight),
		chromedp.UserDataDir(profile),
	)
	defer allocCancel()

	tabCtx, tabCancel := chromedp.NewContext(allocCtx)
	defer tabCancel()

	var (
		consoleMu sync.Mutex
		entries   = []previewConsoleEntry{}
	)
	chromedp.ListenTarget(tabCtx, func(ev any) {
		switch e := ev.(type) {
		case *runtime.EventConsoleAPICalled:
			level := string(e.Type)
			if level == "warning" {
				level = "warn"
			}
			parts := make([]string, 0, len(e.Args))
			for _, arg := range e.Args {
				if arg.Description != "" {
					parts = append(parts, arg.Description)
				} else if len(arg.Value) > 0 {
					parts = append(parts, strings.Trim(string(arg.Value), `"`))
				}
			}
			consoleMu.Lock()
			entries = append(entries, previewConsoleEntry{
				Level: level,
				Text:  strings.Join(parts, " "),
			})
			consoleMu.Unlock()
		case *runtime.EventExceptionThrown:
			msg := e.ExceptionDetails.Text
			if e.ExceptionDetails.Exception != nil && e.ExceptionDetails.Exception.Description != "" {
				msg = e.ExceptionDetails.Exception.Description
			}
			consoleMu.Lock()
			entries = append(entries, previewConsoleEntry{
				Level: "error",
				Text:  msg,
			})
			consoleMu.Unlock()
		}
	})

	var (
		measuredHeight float64
		pngBytes       []byte
	)

	err = chromedp.Run(tabCtx,
		emulation.SetDeviceMetricsOverride(int64(width), artifactMinHeight, 1, false),
		chromedp.Navigate("about:blank"),
		chromedp.ActionFunc(func(ctx context.Context) error {
			ft, err := page.GetFrameTree().Do(ctx)
			if err != nil {
				return fmt.Errorf("get frame tree: %w", err)
			}
			if err := page.SetDocumentContent(ft.Frame.ID, preparedHTML).Do(ctx); err != nil {
				return fmt.Errorf("set document content: %w", err)
			}
			return nil
		}),
		// Let inline scripts execute and layout settle across two animation frames.
		chromedp.Evaluate(`new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))`, nil, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
			return p.WithAwaitPromise(true)
		}),
		chromedp.Evaluate(`Math.ceil(Math.max(
			document.documentElement ? document.documentElement.scrollHeight : 0,
			document.body ? document.body.scrollHeight : 0
		))`, &measuredHeight),
		chromedp.ActionFunc(func(ctx context.Context) error {
			clipH := int(math.Ceil(measuredHeight))
			if clipH < artifactMinHeight {
				clipH = artifactMinHeight
			}
			if clipH > artifactMaxHeight {
				clipH = artifactMaxHeight
			}
			if err := emulation.SetDeviceMetricsOverride(int64(width), int64(clipH), 1, false).Do(ctx); err != nil {
				return fmt.Errorf("resize viewport: %w", err)
			}
			return nil
		}),
		chromedp.Evaluate(`new Promise(r => requestAnimationFrame(r))`, nil, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
			return p.WithAwaitPromise(true)
		}),
		chromedp.ActionFunc(func(ctx context.Context) error {
			buf, err := page.CaptureScreenshot().WithFormat(page.CaptureScreenshotFormatPng).Do(ctx)
			if err != nil {
				return fmt.Errorf("capture screenshot: %w", err)
			}
			pngBytes = buf
			return nil
		}),
	)
	if err != nil {
		return nil, 0, nil, err
	}

	contentHeight := int(math.Ceil(measuredHeight))
	if contentHeight < 1 {
		contentHeight = 1
	}

	consoleMu.Lock()
	outConsole := append([]previewConsoleEntry(nil), entries...)
	consoleMu.Unlock()
	if outConsole == nil {
		outConsole = []previewConsoleEntry{}
	}
	return pngBytes, contentHeight, outConsole, nil
}

// pruneOldPreviews keeps at most maxKeep preview_*.png files in dir, removing
// the oldest files by modification time (tie-breaking on filename).
func pruneOldPreviews(dir string, maxKeep int) {
	if maxKeep <= 0 {
		return
	}
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		name    string
		modTime time.Time
	}
	var files []item
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasPrefix(de.Name(), "preview_") || !strings.HasSuffix(de.Name(), ".png") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		files = append(files, item{name: de.Name(), modTime: info.ModTime()})
	}
	if len(files) <= maxKeep {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].name < files[j].name
	})
	for _, f := range files[:len(files)-maxKeep] {
		_ = os.Remove(filepath.Join(dir, f.name))
	}
}

// publishVisualArtifact validates and persists a durable P15 visual artifact
// bound to (threadID, turnID, sessionID), writes the prepared HTML bundle to
// <dataDir>/artifacts/<thread_id>/<id>.html, records the SQLite row, and emits
// artifact.rendered on WS + the durable event log.
func (s *Server) publishVisualArtifact(ctx context.Context, threadID, turnID, sessionID, title, rawHTML string, height int) (htmlRenderResult, error) {
	_ = ctx
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return htmlRenderResult{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return htmlRenderResult{}, errConflict("thread " + threadID + " is archived")
	}

	title = strings.TrimSpace(title)
	if title == "" || len([]rune(title)) > artifactTitleMaxChars {
		return htmlRenderResult{}, errInvalid(fmt.Sprintf("title is required and must be 1..%d characters", artifactTitleMaxChars))
	}
	if height < artifactMinHeight || height > artifactMaxHeight {
		return htmlRenderResult{}, errInvalid(fmt.Sprintf("height must be between %d and %d (got %d)", artifactMinHeight, artifactMaxHeight, height))
	}
	if turnID != "" && s.store.CountVisualArtifactsForTurn(turnID) >= artifactMaxPerTurn {
		return htmlRenderResult{}, errConflict(fmt.Sprintf("turn %s already has %d visual artifacts (cap is %d per turn)", turnID, artifactMaxPerTurn, artifactMaxPerTurn))
	}

	prepared, warnings, err := prepareArtifactHTML(rawHTML, "dark", s.allowedArtifactImageRoots(th), false)
	if err != nil {
		return htmlRenderResult{}, err
	}

	id, err := s.store.NextVisualArtifactID()
	if err != nil {
		return htmlRenderResult{}, errInternal("mint artifact id: " + err.Error())
	}
	dir := s.artifactsDir(threadID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return htmlRenderResult{}, errInternal("create artifacts dir: " + err.Error())
	}
	relFile := id + ".html"
	fullPath := filepath.Join(dir, relFile)
	if err := os.WriteFile(fullPath, []byte(prepared), 0o600); err != nil {
		return htmlRenderResult{}, errInternal("write artifact html: " + err.Error())
	}

	var turnPtr, sesPtr *string
	if turnID != "" {
		t := turnID
		turnPtr = &t
	}
	if sessionID != "" {
		sid := sessionID
		sesPtr = &sid
	}
	rec, err := s.store.CreateVisualArtifact(storepkg.VisualArtifact{
		ID:         id,
		ThreadID:   threadID,
		TurnID:     turnPtr,
		SessionID:  sesPtr,
		Title:      title,
		Height:     height,
		ByteLength: len(prepared),
		FilePath:   relFile,
	})
	if err != nil {
		_ = os.Remove(fullPath)
		return htmlRenderResult{}, err
	}

	htmlURL := fmt.Sprintf("/api/v1/threads/%s/artifacts/%s/html", threadID, rec.ID)
	payload := map[string]any{
		"artifact_id": rec.ID,
		"turn_id":     turnID,
		"title":       rec.Title,
		"height":      rec.Height,
		"byte_length": rec.ByteLength,
		"html_url":    htmlURL,
	}
	s.emitThreadEvent(threadID, sesPtr, "artifact.rendered", payload)
	s.event("artifact.rendered", eventRefs{projectID: th.ProjectID, threadID: threadID, sessionID: sessionID}, payload)

	return htmlRenderResult{
		ArtifactID: rec.ID,
		Title:      rec.Title,
		Height:     rec.Height,
		URL:        htmlURL,
		ByteLength: rec.ByteLength,
		Warnings:   warnings,
	}, nil
}

// --- Operator REST endpoints (behind /api/* auth) ----------------------------

func (s *Server) handleListArtifacts(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	rows := s.store.ListVisualArtifacts(threadID)
	out := make([]visualArtifactView, 0, len(rows))
	for _, a := range rows {
		out = append(out, toVisualArtifactView(a))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetArtifact(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	artifactID := r.PathValue("artifactId")
	a, ok := s.store.GetVisualArtifact(artifactID)
	if !ok || a.ThreadID != threadID {
		mapAPIError(w, errNotFound("visual artifact "+artifactID))
		return
	}
	writeJSON(w, http.StatusOK, toVisualArtifactView(a))
}

// handleGetArtifactSubresource dispatches both:
//   - GET /api/v1/threads/{id}/artifacts/previews/{previewId}.png
//   - GET /api/v1/threads/{id}/artifacts/{artifactId}/html
//
// avoiding Go 1.22+ ServeMux pattern ambiguity on .../artifacts/previews/html.
func (s *Server) handleGetArtifactSubresource(w http.ResponseWriter, r *http.Request) {
	seg1 := r.PathValue("seg1")
	seg2 := r.PathValue("seg2")
	if seg1 == "previews" {
		s.serveArtifactPreview(w, r, r.PathValue("id"), seg2)
		return
	}
	if seg2 == "html" {
		s.serveArtifactHTML(w, r, r.PathValue("id"), seg1)
		return
	}
	mapAPIError(w, errNotFound("artifact resource "+seg1+"/"+seg2))
}

func (s *Server) serveArtifactHTML(w http.ResponseWriter, _ *http.Request, threadID, artifactID string) {
	a, ok := s.store.GetVisualArtifact(artifactID)
	if !ok || a.ThreadID != threadID {
		mapAPIError(w, errNotFound("visual artifact "+artifactID))
		return
	}
	fullPath := filepath.Join(s.artifactsDir(threadID), filepath.Base(a.FilePath))
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			mapAPIError(w, errNotFound("visual artifact html "+artifactID))
			return
		}
		mapAPIError(w, errInternal("read visual artifact html: "+err.Error()))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", artifactCSP)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) serveArtifactPreview(w http.ResponseWriter, _ *http.Request, threadID, previewParam string) {
	if _, ok := s.store.GetThread(threadID); !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	rawParam := strings.TrimSuffix(previewParam, ".png")
	if rawParam == "" || !reSafePreviewID.MatchString(rawParam) {
		mapAPIError(w, errInvalid("invalid preview id"))
		return
	}
	fullPath := filepath.Join(s.artifactPreviewsDir(threadID), "preview_"+rawParam+".png")
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			mapAPIError(w, errNotFound("preview "+rawParam))
			return
		}
		mapAPIError(w, errInternal("read preview png: "+err.Error()))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleDeleteArtifact(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	artifactID := r.PathValue("artifactId")
	th, ok := s.store.GetThread(threadID)
	if !ok {
		mapAPIError(w, errNotFound("thread "+threadID))
		return
	}
	a, ok := s.store.GetVisualArtifact(artifactID)
	if !ok || a.ThreadID != threadID {
		mapAPIError(w, errNotFound("visual artifact "+artifactID))
		return
	}
	if err := s.store.DeleteVisualArtifact(a.ID); err != nil {
		mapAPIError(w, err)
		return
	}
	fullPath := filepath.Join(s.artifactsDir(threadID), filepath.Base(a.FilePath))
	_ = os.Remove(fullPath)

	payload := map[string]any{"artifact_id": a.ID}
	s.emitThreadEvent(threadID, nil, "artifact.deleted", payload)
	s.event("artifact.deleted", eventRefs{projectID: th.ProjectID, threadID: threadID}, payload)
	w.WriteHeader(http.StatusNoContent)
}
