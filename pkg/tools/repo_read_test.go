package tools

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// repo-read must reach ANY repo via the Gitea contents API (not just a mounted
// one): a directory lists dirs-first, a file returns decoded content.
func TestRepoReadListsDirAndReadsFile(t *testing.T) {
	gitea := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/contents/deploy"):
			// directory listing
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"name": "hubble.yaml", "type": "file"},
				{"name": "charts", "type": "dir"},
			})
		case strings.HasSuffix(r.URL.Path, "/contents/deploy/hubble.yaml"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64",
				"content":  base64.StdEncoding.EncodeToString([]byte("enabled: false\n")),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gitea.Close()

	tool := NewRepoReadTool(NewGiteaAPITool(gitea.URL, "tok"))

	dir := tool.Execute(map[string]any{"repo": "acme/infra", "path": "deploy"})
	if dir.Error != "" {
		t.Fatalf("dir read errored: %s", dir.Error)
	}
	// dirs first, then files
	if !strings.Contains(dir.Output, "charts/") || !strings.Contains(dir.Output, "hubble.yaml") {
		t.Fatalf("dir listing missing entries: %q", dir.Output)
	}
	if strings.Index(dir.Output, "charts/") > strings.Index(dir.Output, "hubble.yaml") {
		t.Fatalf("directories must sort before files: %q", dir.Output)
	}

	file := tool.Execute(map[string]any{"repo": "acme/infra", "path": "deploy/hubble.yaml"})
	if file.Error != "" {
		t.Fatalf("file read errored: %s", file.Error)
	}
	if !strings.Contains(file.Output, "enabled: false") {
		t.Fatalf("file content not decoded: %q", file.Output)
	}

	missing := tool.Execute(map[string]any{"repo": "acme/infra", "path": "nope"})
	if missing.Error == "" || !strings.Contains(missing.Error, "not found") {
		t.Fatalf("missing path should return a helpful not-found error, got %q/%q", missing.Output, missing.Error)
	}
}
