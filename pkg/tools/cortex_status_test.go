package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// cortex-status must report the pipeline state of a dispatched job, filtered to
// an issue — the interlocutor answering "how's that coming?" with real state.
func TestCortexStatusReportsJobForIssue(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/cortex/tasks") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "hf-019f9ecbc906-0712bc4a12", "status": "review", "attempt": 1,
				"issue_repo": "kit/hirdforge", "issue_number": 486, "issue_title": "Add IsEmpty",
				"pr_repo": "kit/hirdforge", "pr_number": 487},
			{"id": "hf-other", "status": "building", "attempt": 2, "issue_repo": "kit/hirdforge", "issue_number": 999},
		})
	}))
	defer gw.Close()

	tool := NewCortexStatusTool(gw.URL)

	got := tool.Execute(map[string]any{"issue": "486"})
	if got.Error != "" {
		t.Fatalf("errored: %s", got.Error)
	}
	if !strings.Contains(got.Output, "status: review") || !strings.Contains(got.Output, "#487") {
		t.Fatalf("job status for #486 not reported: %q", got.Output)
	}
	if strings.Contains(got.Output, "#999") {
		t.Fatalf("issue filter leaked other jobs: %q", got.Output)
	}

	// A '#' prefix on the issue must still match.
	if h := tool.Execute(map[string]any{"issue": "#486"}); !strings.Contains(h.Output, "review") {
		t.Fatalf("'#'-prefixed issue not matched: %q/%q", h.Output, h.Error)
	}

	// No match → a helpful message, not an error.
	none := tool.Execute(map[string]any{"issue": "12345"})
	if none.Error != "" || !strings.Contains(none.Output, "No active Cortex job") {
		t.Fatalf("missing job should be a friendly note, got %q/%q", none.Output, none.Error)
	}
}

// No gateway URL → a clear error, not a panic.
func TestCortexStatusRequiresGatewayURL(t *testing.T) {
	if r := NewCortexStatusTool("").Execute(map[string]any{"issue": "1"}); r.Error == "" {
		t.Fatal("expected an error when no gateway URL is configured")
	}
}
