package main

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	workbenchweb "github.com/sovereignty-labs/hirdforge-workbench/web"
)

// TestStaticWebHandlerCacheHeaders pins the cache contract for the embedded
// frontend: hashed /assets/* paths are immutable and cacheable forever, while
// everything else (index.html above all) is forced to revalidate so a stale
// index.html can never survive a workbench-promote upgrade.
func TestStaticWebHandlerCacheHeaders(t *testing.T) {
	sub, err := fs.Sub(workbenchweb.Dist, "dist")
	if err != nil {
		t.Fatalf("embed dist: %v", err)
	}
	h := staticWebHandler(sub, "abc1234")

	// Pick a real hashed asset out of the embedded dist so this test tracks
	// whatever the current Vite build emitted.
	var assetPath string
	err = fs.WalkDir(sub, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".js") {
			assetPath = "/" + p
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk assets: %v", err)
	}
	if assetPath == "" {
		t.Fatal("no .js asset found under embedded dist/assets")
	}

	tests := []struct {
		name       string
		path       string
		wantCache  string
		wantPragma string
		wantETag   string
		wantStatus int
	}{
		{
			name:       "root index.html never cached",
			path:       "/",
			wantCache:  "no-cache, no-store, must-revalidate",
			wantPragma: "no-cache",
			wantETag:   `"abc1234"`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "explicit index.html never cached",
			path:       "/index.html",
			wantCache:  "no-cache, no-store, must-revalidate",
			wantPragma: "no-cache",
			wantETag:   `"abc1234"`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "hashed asset cached forever",
			path:       assetPath,
			wantCache:  "public, max-age=31536000, immutable",
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
			res := rec.Result()
			// http.FileServerFS 301-redirects "/index.html" to the clean path
			// ("/"); follow it so the cache contract is asserted where the
			// document is actually served from.
			if res.StatusCode == http.StatusMovedPermanently {
				loc, err := res.Location()
				if err != nil {
					t.Fatalf("%s: redirect without Location: %v", tt.path, err)
				}
				// The Location may be relative ("./"); resolve it against the
				// original request URL.
				reqURL, err := url.Parse(tt.path)
				if err != nil {
					t.Fatalf("%s: bad request url: %v", tt.path, err)
				}
				target := reqURL.ResolveReference(loc).RequestURI()
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
				res = rec.Result()
			}
			if res.StatusCode != tt.wantStatus {
				t.Fatalf("%s: status = %d, want %d", tt.path, res.StatusCode, tt.wantStatus)
			}
			if got := res.Header.Get("Cache-Control"); got != tt.wantCache {
				t.Errorf("%s: Cache-Control = %q, want %q", tt.path, got, tt.wantCache)
			}
			if tt.wantPragma != "" {
				if got := res.Header.Get("Pragma"); got != tt.wantPragma {
					t.Errorf("%s: Pragma = %q, want %q", tt.path, got, tt.wantPragma)
				}
				if got := res.Header.Get("Expires"); got != "0" {
					t.Errorf("%s: Expires = %q, want %q", tt.path, got, "0")
				}
			}
			if tt.wantETag != "" {
				if got := res.Header.Get("ETag"); got != tt.wantETag {
					t.Errorf("%s: ETag = %q, want %q", tt.path, got, tt.wantETag)
				}
			}
		})
	}
}

// TestStaticWebHandlerEmptyCommit pins that an unset buildCommit simply omits
// the ETag (never emits an empty one) while the no-store contract still holds.
func TestStaticWebHandlerEmptyCommit(t *testing.T) {
	mem := fstest.MapFS{
		"index.html": {Data: []byte("<html></html>")},
	}
	h := staticWebHandler(mem, "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	res := rec.Result()
	if got := res.Header.Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := res.Header.Get("ETag"); got != "" {
		t.Errorf("ETag should be omitted with empty commit, got %q", got)
	}
}

// TestStaticWebHandlerPWAAssets pins that the PWA manifest and PNG icons are
// served directly with their proper Content-Type headers rather than falling
// back to text/html or text/plain.
func TestStaticWebHandlerPWAAssets(t *testing.T) {
	sub, err := fs.Sub(workbenchweb.Dist, "dist")
	if err != nil {
		t.Fatalf("embed dist: %v", err)
	}
	h := staticWebHandler(sub, "abc1234")

	cases := []struct {
		path         string
		wantMimePref string
	}{
		{path: "/manifest.webmanifest", wantMimePref: "application/manifest+json"},
		{path: "/apple-touch-icon.png", wantMimePref: "image/png"},
		{path: "/icon-192.png", wantMimePref: "image/png"},
		{path: "/icon-512.png", wantMimePref: "image/png"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			res := rec.Result()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", tc.path, res.StatusCode)
			}
			ct := res.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, tc.wantMimePref) {
				t.Fatalf("GET %s Content-Type = %q, want prefix %q", tc.path, ct, tc.wantMimePref)
			}
			if rec.Body.Len() == 0 {
				t.Fatalf("GET %s returned empty body", tc.path)
			}
		})
	}
}

// TestStaticWebHandlerPairFallback pins the phone-pairing deep link: GET /pair
// serves the SPA shell (index.html, 200 HTML) so <origin>/pair#token=... boots
// the React app instead of 404ing, while an unrelated unknown path still 404s.
func TestStaticWebHandlerPairFallback(t *testing.T) {
	h := staticWebHandler(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>workbench</title>")},
	}, "abc1234")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pair", nil))
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /pair status = %d, want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /pair Content-Type = %q, want text/html", ct)
	}
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "<!doctype html>") {
		t.Errorf("GET /pair body = %q, want the index.html shell", body)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
		t.Errorf("GET /pair Cache-Control = %q, want the no-store contract", got)
	}

	// An unknown path (not /pair) is NOT rewritten into the shell.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/pairing", nil))
	if rec2.Result().StatusCode != http.StatusNotFound {
		t.Errorf("GET /pairing status = %d, want 404 (only exact /pair falls back)", rec2.Result().StatusCode)
	}
}
