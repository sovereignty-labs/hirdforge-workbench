package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// cortexStatusTool lets the interlocutor check on Cortex jobs it dispatched — the
// pipeline state the operator can see but a read-only steward otherwise cannot:
// queued/building/review/approved/merged/failed, attempt count, PR, and gate. It
// reads the gateway's /api/v1/cortex/tasks in-cluster (the agent-default policy
// already permits egress to the gateway on 8080). Read-only — it observes the
// pipeline, it never drives it.
type cortexStatusTool struct {
	gatewayURL string
	client     *http.Client
}

// NewCortexStatusTool builds the job-status tool over the gateway URL.
func NewCortexStatusTool(gatewayURL string) *cortexStatusTool {
	return &cortexStatusTool{
		gatewayURL: strings.TrimRight(strings.TrimSpace(gatewayURL), "/"),
		client:     &http.Client{Timeout: 10 * time.Second},
	}
}

func (t *cortexStatusTool) Name() string { return "cortex-status" }

func (t *cortexStatusTool) Description() string {
	return "Check the status of Cortex jobs you dispatched: queued/building/review/approved/merged/failed (with retry/attempt count, PR, and gate). Filter by issue number and/or repo. Use this to answer 'how's that task coming?' about work you sent to the fleet."
}

func (t *cortexStatusTool) Parameters() map[string]string {
	return map[string]string{
		"issue":  "issue number to check (optional; omit to list active jobs)",
		"repo":   "owner/repo (optional; default the platform repo)",
		"status": "filter by status, e.g. building, review, failed (optional)",
	}
}

func (t *cortexStatusTool) Execute(args map[string]interface{}) ToolResult {
	if t.gatewayURL == "" {
		return ToolResult{Error: "no gateway URL configured — cannot reach Cortex to check job status"}
	}
	q := url.Values{}
	if repo := strings.TrimSpace(stringifyArg(args, "repo")); repo != "" {
		q.Set("repo", repo)
	}
	if st := strings.TrimSpace(stringifyArg(args, "status")); st != "" {
		q.Set("status", st)
	}
	endpoint := t.gatewayURL + "/api/v1/cortex/tasks"
	if s := q.Encode(); s != "" {
		endpoint += "?" + s
	}
	resp, err := t.client.Get(endpoint)
	if err != nil {
		return ToolResult{Error: "could not reach Cortex: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return ToolResult{Error: "Cortex is not enabled on this gateway"}
	}
	if resp.StatusCode >= 400 {
		return ToolResult{Error: fmt.Sprintf("Cortex returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}
	}

	tasks := parseCortexTasks(body)
	issueFilter := strings.TrimPrefix(strings.TrimSpace(stringifyArg(args, "issue")), "#")
	var matched []map[string]interface{}
	for _, tk := range tasks {
		if issueFilter != "" && fmt.Sprint(cortexTaskNum(tk["issue_number"])) != issueFilter {
			continue
		}
		matched = append(matched, tk)
	}
	if len(matched) == 0 {
		if issueFilter != "" {
			return ToolResult{Output: fmt.Sprintf("No active Cortex job for issue #%s — it may have already finished (check the issue's PR) or not been dispatched yet.", issueFilter)}
		}
		return ToolResult{Output: "No active Cortex jobs right now."}
	}
	var b strings.Builder
	for _, tk := range matched {
		b.WriteString(formatCortexTask(tk))
	}
	return ToolResult{Output: strings.TrimRight(b.String(), "\n")}
}

// parseCortexTasks accepts either a bare array or a {tasks:[...]} wrapper.
func parseCortexTasks(body []byte) []map[string]interface{} {
	var tasks []map[string]interface{}
	if json.Unmarshal(body, &tasks) == nil {
		return tasks
	}
	var wrap struct {
		Tasks []map[string]interface{} `json:"tasks"`
	}
	if json.Unmarshal(body, &wrap) == nil {
		return wrap.Tasks
	}
	return nil
}

func formatCortexTask(tk map[string]interface{}) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Job %s — status: %s", shortTaskID(fmt.Sprint(tk["id"])), fmt.Sprint(tk["status"]))
	if a := cortexTaskNum(tk["attempt"]); a > 0 {
		fmt.Fprintf(&b, " (attempt %d)", a)
	}
	b.WriteString("\n")
	if n := cortexTaskNum(tk["issue_number"]); n > 0 {
		fmt.Fprintf(&b, "  issue: %s#%d %s\n", fmt.Sprint(tk["issue_repo"]), n, fmt.Sprint(tk["issue_title"]))
	}
	if pr := cortexTaskNum(tk["pr_number"]); pr > 0 {
		repo := fmt.Sprint(tk["pr_repo"])
		if repo == "" || repo == "<nil>" {
			repo = fmt.Sprint(tk["issue_repo"])
		}
		fmt.Fprintf(&b, "  PR: %s#%d\n", repo, pr)
	}
	if fc := fmt.Sprint(tk["failure_context"]); fc != "" && fc != "<nil>" {
		b.WriteString("  a prior attempt failed its gate; the evidence was carried into the retry\n")
	}
	return b.String()
}

func cortexTaskNum(v interface{}) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

func shortTaskID(id string) string {
	if len(id) > 22 {
		return id[:22]
	}
	return id
}
