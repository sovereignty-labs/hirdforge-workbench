package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func newWidgetsTestServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Addr:    "127.0.0.1:0",
		DataDir: t.TempDir(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func doWidgetReq(t *testing.T, srv *Server, method, target string, body any, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestWidgetsCRUDLifecycleAndOrdering(t *testing.T) {
	srv := newWidgetsTestServer(t, nil)

	// Empty list -> 200 {"widgets": []}
	rec := doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/widgets = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Widgets []widgetResponse `json:"widgets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Widgets) != 0 {
		t.Fatalf("initial widgets = %d, want 0", len(listResp.Widgets))
	}

	// Create first widget (defaults height_px=180, enabled=true, kind=custom, version=1.0.0)
	rec = doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          "Fleet Gauge",
		"description":   "Shows live tok/s",
		"author":        "kit",
		"icon":          "gauge",
		"position":      10,
		"subscriptions": []string{"lanes", "active_threads"},
		"html":          "<div>gauge</div>",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST create = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var w1 widgetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &w1); err != nil {
		t.Fatal(err)
	}
	if w1.ID == "" || w1.Name != "Fleet Gauge" || w1.HeightPx != 180 || !w1.Enabled || w1.Kind != "custom" || w1.Version != "1.0.0" {
		t.Fatalf("w1 = %+v", w1)
	}

	// Create second widget with smaller position -> should appear first in list.
	rec = doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          "PR Pulse",
		"position":      2,
		"height_px":     260,
		"subscriptions": []string{"prs"},
		"html":          "<div>prs</div>",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST w2 = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var w2 widgetResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &w2)

	// GET list checks order: w2 (pos 2) before w1 (pos 10).
	rec = doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets", nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Widgets) != 2 || listResp.Widgets[0].ID != w2.ID || listResp.Widgets[1].ID != w1.ID {
		t.Fatalf("list order wrong: %+v", listResp.Widgets)
	}

	// GET single widget
	rec = doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets/"+w1.ID, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET single = %d, want 200", rec.Code)
	}
	rec = doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets/rw_missing", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing = %d, want 404", rec.Code)
	}

	// PATCH widget
	rec = doWidgetReq(t, srv, http.MethodPatch, "/api/v1/widgets/"+w1.ID, map[string]any{
		"name":          "Fleet Gauge Pro",
		"enabled":       false,
		"position":      1,
		"height_px":     500, // clamped to 420
		"subscriptions": []string{"lanes", "voice", "schedules"},
		"html":          "<div>updated</div>",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var patched widgetResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched.Name != "Fleet Gauge Pro" || patched.Enabled || patched.Position != 1 || patched.HeightPx != 420 ||
		patched.HTML != "<div>updated</div>" || !reflect.DeepEqual(patched.Subscriptions, []string{"lanes", "voice", "schedules"}) {
		t.Fatalf("patched = %+v", patched)
	}

	// DELETE custom widget
	rec = doWidgetReq(t, srv, http.MethodDelete, "/api/v1/widgets/"+w2.ID, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204 (%s)", rec.Code, rec.Body.String())
	}
	// Second DELETE -> 404
	rec = doWidgetReq(t, srv, http.MethodDelete, "/api/v1/widgets/"+w2.ID, nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE = %d, want 404", rec.Code)
	}

	// Built-in widget cannot be deleted -> 409
	builtin, err := srv.store.CreateRailWidget(storepkg.RailWidget{
		Name:    "Telemetry",
		Kind:    "builtin",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = doWidgetReq(t, srv, http.MethodDelete, "/api/v1/widgets/"+builtin.ID, nil, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE builtin = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
}

func TestWidgetsValidationHardening(t *testing.T) {
	srv := newWidgetsTestServer(t, nil)

	// Missing name -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{"html": "<div>x</div>"}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing name = %d, want 400", rec.Code)
	}
	// Empty/whitespace name -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "   "}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank name = %d, want 400", rec.Code)
	}
	// Name > 80 runes -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": strings.Repeat("a", 81)}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("long name = %d, want 400", rec.Code)
	}
	// Multiline name -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "line1\nline2"}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("multiline name = %d, want 400", rec.Code)
	}
	// Disallowed subscription -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          "Bad Sub",
		"subscriptions": []string{"lanes", "secrets"},
	}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown subscription = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	// Empty subscription entry -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          "Empty Sub",
		"subscriptions": []string{""},
	}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty subscription = %d, want 400", rec.Code)
	}
	// Disallowed kind -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name": "Fake Builtin",
		"kind": "builtin",
	}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("builtin kind on POST = %d, want 400", rec.Code)
	}
	// HTML > 65536 bytes -> 400
	if rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name": "Huge HTML",
		"html": strings.Repeat("x", 65537),
	}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized html = %d, want 400", rec.Code)
	}

	// Exact 65536 bytes HTML + low height clamped to 80 + all 5 valid subscriptions -> 201
	rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          strings.Repeat("b", 80),
		"height_px":     12,
		"subscriptions": []string{"lanes", "active_threads", "prs", "voice", "schedules", "LANES"},
		"html":          strings.Repeat("x", 65536),
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("boundary valid widget = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var got widgetResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.HeightPx != 80 {
		t.Fatalf("height_px = %d, want clamped 80", got.HeightPx)
	}
	wantSubs := []string{"lanes", "active_threads", "prs", "voice", "schedules"}
	if !reflect.DeepEqual(got.Subscriptions, wantSubs) {
		t.Fatalf("subscriptions = %v, want %v", got.Subscriptions, wantSubs)
	}

	// Empty PATCH -> 400
	if rec := doWidgetReq(t, srv, http.MethodPatch, "/api/v1/widgets/"+got.ID, map[string]any{}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty PATCH = %d, want 400", rec.Code)
	}
}

func TestWidgetsExportAndImportRoundTrip(t *testing.T) {
	srv := newWidgetsTestServer(t, nil)

	rec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets", map[string]any{
		"name":          `GPU "Turbo" Meter / v2!`,
		"description":   "Portable telemetry meter",
		"author":        "community",
		"version":       "1.2.0",
		"icon":          "bolt",
		"height_px":     220,
		"subscriptions": []string{"lanes", "prs"},
		"html":          "<!doctype html><html><body>meter</body></html>",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	var created widgetResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Export
	expRec := doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets/"+created.ID+"/export", nil, nil)
	if expRec.Code != http.StatusOK {
		t.Fatalf("export = %d, want 200 (%s)", expRec.Code, expRec.Body.String())
	}
	cd := expRec.Header().Get("Content-Disposition")
	wantCD := `attachment; filename="gpu-turbo-meter-v2.wb-widget.json"`
	if cd != wantCD {
		t.Fatalf("Content-Disposition = %q, want %q", cd, wantCD)
	}
	var manifest widgetManifest
	if err := json.Unmarshal(expRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.SchemaVersion != 1 || manifest.Name != created.Name || manifest.Author != "community" ||
		manifest.Version != "1.2.0" || manifest.HeightPx == nil || *manifest.HeightPx != 220 ||
		!reflect.DeepEqual(manifest.Subscriptions, []string{"lanes", "prs"}) {
		t.Fatalf("exported manifest wrong: %+v", manifest)
	}

	// Import round-trip
	impRec := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets/import", expRec.Body.String(), nil)
	if impRec.Code != http.StatusCreated {
		t.Fatalf("import = %d, want 201 (%s)", impRec.Code, impRec.Body.String())
	}
	var imported widgetResponse
	_ = json.Unmarshal(impRec.Body.Bytes(), &imported)
	if imported.ID == created.ID || imported.Name != created.Name || imported.HTML != created.HTML ||
		imported.HeightPx != 220 || imported.Kind != "custom" {
		t.Fatalf("imported widget wrong: %+v", imported)
	}

	// Reject unsupported schema_version
	badVer := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets/import", map[string]any{
		"schema_version": 2,
		"name":           "Future",
		"subscriptions":  []string{"lanes"},
		"html":           "<div>hi</div>",
	}, nil)
	if badVer.Code != http.StatusBadRequest {
		t.Fatalf("bad schema_version = %d, want 400", badVer.Code)
	}

	// Reject unknown subscription on import
	badSub := doWidgetReq(t, srv, http.MethodPost, "/api/v1/widgets/import", map[string]any{
		"schema_version": 1,
		"name":           "Evil",
		"subscriptions":  []string{"admin_tokens"},
		"html":           "<div>hi</div>",
	}, nil)
	if badSub.Code != http.StatusBadRequest {
		t.Fatalf("bad import subscription = %d, want 400", badSub.Code)
	}

	// Export missing -> 404
	if miss := doWidgetReq(t, srv, http.MethodGet, "/api/v1/widgets/rw_none/export", nil, nil); miss.Code != http.StatusNotFound {
		t.Fatalf("export missing = %d, want 404", miss.Code)
	}
}

func TestWidgetsAuthCSRFRBAC(t *testing.T) {
	// 1. Single-token mode: unauthenticated fails 401; Bearer token succeeds.
	tokSrv := newWidgetsTestServer(t, func(c *Config) { c.Token = "test-secret-token" })
	if rec := doWidgetReq(t, tokSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "NoAuth"}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token mode unauthed POST = %d, want 401", rec.Code)
	}
	if rec := doWidgetReq(t, tokSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "Authed"}, map[string]string{
		"Authorization": "Bearer test-secret-token",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("token mode authed POST = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}

	// 2. Multi-user mode: CSRF enforced on cookie writes; viewer denied 403; member/owner allowed.
	muSrv := newWidgetsTestServer(t, nil)
	owner, err := muSrv.store.CreateUser(storepkg.User{Username: "owner1", Role: "owner", PasswordHash: "hash"})
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := muSrv.store.CreateUser(storepkg.User{Username: "viewer1", Role: "viewer", PasswordHash: "hash"})
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

	ownerRawTok := "owner-session-token-123"
	ownerCSRF := "owner-csrf-token-123"
	if _, err := muSrv.store.CreateAuthSession(storepkg.AuthSession{
		UserID:    owner.ID,
		TokenHash: hashSessionToken(ownerRawTok),
		CSRFToken: ownerCSRF,
		ExpiresAt: exp,
	}); err != nil {
		t.Fatal(err)
	}
	ownerCookie := &http.Cookie{Name: multiUserSessionCookieName, Value: ownerRawTok}

	viewerRawTok := "viewer-session-token-456"
	viewerCSRF := "viewer-csrf-token-456"
	if _, err := muSrv.store.CreateAuthSession(storepkg.AuthSession{
		UserID:    viewer.ID,
		TokenHash: hashSessionToken(viewerRawTok),
		CSRFToken: viewerCSRF,
		ExpiresAt: exp,
	}); err != nil {
		t.Fatal(err)
	}
	viewerCookie := &http.Cookie{Name: multiUserSessionCookieName, Value: viewerRawTok}

	// Anonymous -> 401
	if rec := doWidgetReq(t, muSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "Anon"}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("multi-user anon POST = %d, want 401", rec.Code)
	}
	// Owner without X-CSRF-Token -> 403
	if rec := doWidgetReq(t, muSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "NoCSRF"}, nil, ownerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("owner missing CSRF = %d, want 403", rec.Code)
	}
	// Owner with valid X-CSRF-Token -> 201
	rec := doWidgetReq(t, muSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "Owner Widget"}, map[string]string{
		"X-CSRF-Token": ownerCSRF,
	}, ownerCookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner valid CSRF POST = %d, want 201 (%s)", rec.Code, rec.Body.String())
	}
	var created widgetResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Viewer CAN list & export (read-only) -> 200
	if rec := doWidgetReq(t, muSrv, http.MethodGet, "/api/v1/widgets", nil, nil, viewerCookie); rec.Code != http.StatusOK {
		t.Fatalf("viewer GET list = %d, want 200", rec.Code)
	}
	if rec := doWidgetReq(t, muSrv, http.MethodGet, "/api/v1/widgets/"+created.ID+"/export", nil, nil, viewerCookie); rec.Code != http.StatusOK {
		t.Fatalf("viewer GET export = %d, want 200", rec.Code)
	}
	// Viewer CANNOT create, patch, import, or delete even with valid CSRF -> 403
	viewerHdr := map[string]string{"X-CSRF-Token": viewerCSRF}
	if rec := doWidgetReq(t, muSrv, http.MethodPost, "/api/v1/widgets", map[string]any{"name": "Viewer Write"}, viewerHdr, viewerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST = %d, want 403", rec.Code)
	}
	if rec := doWidgetReq(t, muSrv, http.MethodPatch, "/api/v1/widgets/"+created.ID, map[string]any{"name": "Hijack"}, viewerHdr, viewerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PATCH = %d, want 403", rec.Code)
	}
	if rec := doWidgetReq(t, muSrv, http.MethodPost, "/api/v1/widgets/import", map[string]any{
		"schema_version": 1, "name": "Viewer Import", "subscriptions": []string{}, "html": "<p>x</p>",
	}, viewerHdr, viewerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer import = %d, want 403", rec.Code)
	}
	if rec := doWidgetReq(t, muSrv, http.MethodDelete, "/api/v1/widgets/"+created.ID, nil, viewerHdr, viewerCookie); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer DELETE = %d, want 403", rec.Code)
	}
}
