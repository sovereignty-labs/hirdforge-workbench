package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

func persistEpisodicState(memoryURL, agent, sessionID string, history []Message, agentName string) {
	if strings.TrimSpace(memoryURL) == "" {
		return
	}
	rawText := extractRawSessionState(history, agentName)
	if len(strings.TrimSpace(rawText)) < 50 {
		return
	}
	payload := map[string]interface{}{
		"agent":         agent,
		"content":       rawText,
		"session_id":    sessionID,
		"message_count": len(history),
	}
	body, _ := json.Marshal(payload)
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(memoryURL, "/")+"/session-state", bytes.NewReader(body))
	if err != nil {
		LogJSON("warn", "episodic state persist failed", map[string]interface{}{"agent": agent, "session_id": sessionID, "error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		LogJSON("warn", "episodic state persist failed", map[string]interface{}{"agent": agent, "session_id": sessionID, "error": err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		LogJSON("warn", "episodic state persist failed", map[string]interface{}{
			"agent":      agent,
			"session_id": sessionID,
			"status":     resp.StatusCode,
			"error":      strings.TrimSpace(string(body)),
		})
	}
}

func loadEpisodicState(memoryURL, agent string) string {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agent) == "" {
		return ""
	}
	client := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(memoryURL, "/")+"/session-state?agent="+url.QueryEscape(agent), nil)
	if err != nil {
		return ""
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	var payload struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.Content)
}

func progressiveTrim(history []Message, maxMessages int) []Message {
	if len(history) == 0 || maxMessages <= 0 {
		return history
	}
	groups := identifyMessageGroups(history)
	if len(groups) <= 3 {
		return history
	}
	trimmedGroups := groups[2:]
	trimmed := make([]Message, 0, len(history))
	for _, group := range trimmedGroups {
		trimmed = append(trimmed, group...)
	}
	return trimmed
}

func buildSessionBootstrapContext(memoryURL, agentName, toolsFile, playbookFile, soulContent string, persona *PersonaRepo) (string, []string) {
	var blocks []string
	contextIDs := make([]string, 0, 12)
	if b, ids := fetchRecentMemoryBlocks(memoryURL, agentName); b != "" {
		blocks = append(blocks, b)
		contextIDs = append(contextIDs, ids...)
	}
	if b, ids := fetchRecentToolLessons(memoryURL, agentName, soulContent); b != "" {
		blocks = append(blocks, b)
		contextIDs = append(contextIDs, ids...)
	}
	if persona != nil {
		if b := loadPersonaSessionContext(persona); b != "" {
			blocks = append(blocks, b)
		}
	} else {
		if b := readContextFileBlock("## Tools Reference", toolsFile); b != "" {
			blocks = append(blocks, b)
		}
		if b := readContextFileBlock("## Playbook Reference", playbookFile); b != "" {
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 {
		return "", contextIDs
	}
	return "Use this reference context for this session.\n\n" + strings.Join(blocks, "\n\n"), contextIDs
}

func readContextFileBlock(title, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			LogJSON("warn", "failed reading context file", map[string]interface{}{"path": path, "error": err.Error()})
		}
		return ""
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return ""
	}
	return title + "\n" + content
}

func fetchMemoryCollectionBlock(memoryURL, collection, title string) (string, []string) {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(collection) == "" {
		return "", nil
	}
	payload := map[string]interface{}{
		"collection": collection,
		"query":      "recent task context summary",
		"n_results":  5,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(memoryURL, "/")+"/query", bytes.NewReader(body))
	if err != nil {
		return "", nil
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil
	}
	var out struct {
		Results []struct {
			ID         string  `json:"id"`
			Content    string  `json:"content"`
			Similarity float64 `json:"similarity"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", nil
	}
	lines := make([]string, 0, len(out.Results))
	ids := make([]string, 0, len(out.Results))
	for _, r := range out.Results {
		if r.Similarity <= 0.5 {
			continue
		}
		content := strings.TrimSpace(r.Content)
		if content == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("- [%.2f] %s", r.Similarity, content))
		if id := strings.TrimSpace(r.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(lines) == 0 {
		return "", ids
	}
	return title + "\n" + strings.Join(lines, "\n"), ids
}

func fetchRecentMemoryBlocks(memoryURL, agentName string) (string, []string) {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agentName) == "" {
		return "", nil
	}
	blocks := make([]string, 0, 2)
	ids := make([]string, 0, 10)
	if b, found := fetchMemoryCollectionBlock(memoryURL, fmt.Sprintf("%s-memory", agentName), "## Recent Memory"); b != "" {
		blocks = append(blocks, b)
		ids = append(ids, found...)
	}
	if b, found := fetchMemoryCollectionBlock(memoryURL, "warband-context", "## Warband Context"); b != "" {
		blocks = append(blocks, b)
		ids = append(ids, found...)
	}
	return strings.Join(blocks, "\n\n"), ids
}

func maybeRememberAction(memoryURL, agentName, sessionID, toolName string, args map[string]interface{}, result toolpkg.ToolResult) {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agentName) == "" || result.Error != "" {
		return
	}
	if toolName == "git-clone" {
		repo := truncateMemoryValue(fmt.Sprint(args["repo"]), 200)
		workspacePath := truncateMemoryValue(ExtractCloneWorkspacePath(result.Output), 300)
		if repo == "" || workspacePath == "" {
			return
		}
		rememberStructuredOutcome(memoryURL, agentName, sessionID, toolName, fmt.Sprintf(
			`CLONED: repo=%q to=%q`,
			repo,
			workspacePath,
		))
		return
	}
	if toolName != "git-commit" && toolName != "write" && toolName != "exec" {
		return
	}
	outLower := strings.ToLower(result.Output)
	keywords := []string{"pull request", "created", "pushed", "merged", "committed"}
	matched := false
	for _, kw := range keywords {
		if strings.Contains(outLower, kw) {
			matched = true
			break
		}
	}
	if !matched {
		return
	}
	repo := truncateMemoryValue(fmt.Sprint(args["repo"]), 200)
	snippet := truncateMemoryValue(result.Output, 100)
	content := fmt.Sprintf(
		`TOOL_SUCCESS: tool=%q repo=%q result=%q`,
		toolName,
		repo,
		snippet,
	)
	rememberStructuredOutcome(memoryURL, agentName, sessionID, toolName, content)
}

func truncateMemoryValue(raw string, limit int) string {
	cleaned := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if cleaned == "<nil>" {
		return ""
	}
	if limit <= 0 {
		return cleaned
	}
	runes := []rune(cleaned)
	if len(runes) <= limit {
		return cleaned
	}
	return string(runes[:limit])
}

func ExtractCloneWorkspacePath(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return ""
	}
	if idx := strings.LastIndex(output, " to "); idx >= 0 {
		return strings.TrimSpace(output[idx+4:])
	}
	if idx := strings.LastIndex(output, " in "); idx >= 0 {
		return strings.TrimSpace(output[idx+4:])
	}
	lines := strings.Split(output, "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func extractFirstURL(output string) string {
	for _, field := range strings.Fields(output) {
		if strings.HasPrefix(field, "http://") || strings.HasPrefix(field, "https://") {
			return strings.TrimRight(field, ".,);]")
		}
	}
	return ""
}

func rememberStructuredOutcome(memoryURL, agentName, sessionID, toolName, content string) {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agentName) == "" || strings.TrimSpace(content) == "" {
		return
	}
	go func() {
		payload := map[string]interface{}{
			"agent":      agentName,
			"collection": fmt.Sprintf("%s-memory", agentName),
			"content":    content,
			"metadata": map[string]interface{}{
				"agent":      agentName,
				"type":       "action_success",
				"tool":       toolName,
				"session_id": sessionID,
				"timestamp":  time.Now().UTC().Format(time.RFC3339),
			},
		}
		body, _ := json.Marshal(payload)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(memoryURL, "/")+"/remember", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		_ = resp.Body.Close()
	}()
}

func summarizeToolFailureArgs(args map[string]interface{}) string {
	parts := make([]string, 0, 3)
	if repo, ok := args["repo"]; ok {
		parts = append(parts, fmt.Sprintf("repo=%v", repo))
	}
	if cmd, ok := args["command"]; ok {
		cmdStr := fmt.Sprintf("%v", cmd)
		if len(cmdStr) > 100 {
			cmdStr = cmdStr[:100] + "..."
		}
		parts = append(parts, fmt.Sprintf("cmd=%s", cmdStr))
	}
	if path, ok := args["path"]; ok {
		parts = append(parts, fmt.Sprintf("path=%v", path))
	}
	return strings.Join(parts, " ")
}

func rememberToolFailure(ctx context.Context, deps Deps, sessionID, taskID, toolName string, args map[string]interface{}, result toolpkg.ToolResult, failureType string) {
	memoryURL, agentName := deps.MemoryURL, deps.AgentName
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agentName) == "" || strings.TrimSpace(result.Error) == "" {
		return
	}
	// E4 (seam §3): harness-initiated memory write — a memory write is a
	// held-class effect (spec §4); consult before posting.
	if ok, _, _ := deps.consultPolicy(ctx, agentpolicy.Effect{
		Kind: agentpolicy.EffectMemoryWrite, SessionID: sessionID, TaskID: taskID,
		AgentName: agentName, Workspace: deps.Workspace, Tool: "remember",
		Summary: "failure memory (" + failureType + "): " + toolName,
	}); !ok {
		return
	}
	argSummary := summarizeToolFailureArgs(args)
	memory := fmt.Sprintf("[FAILURE:%s] tool=%s", failureType, toolName)
	if argSummary != "" {
		memory += " " + argSummary
	}
	memory += fmt.Sprintf(" error=%s", result.Error)
	if len(memory) > 600 {
		memory = memory[:600] + "..."
	}
	go func() {
		payload := map[string]interface{}{
			"agent":      agentName,
			"collection": fmt.Sprintf("%s-memory", agentName),
			"content":    memory,
			"metadata": map[string]string{
				"type":    "tool_failure",
				"tool":    toolName,
				"failure": failureType,
				"session": sessionID,
			},
		}
		body, _ := json.Marshal(payload)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(memoryURL, "/")+"/remember", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		_ = resp.Body.Close()
	}()
}

func rememberToolRecovery(memoryURL, agentName, sessionID, toolName string, args map[string]interface{}, attempt int) {
	if strings.TrimSpace(memoryURL) == "" || strings.TrimSpace(agentName) == "" || attempt <= 1 {
		return
	}
	argSummary := summarizeToolFailureArgs(args)
	memory := fmt.Sprintf("[RECOVERY] tool=%s", toolName)
	if argSummary != "" {
		memory += " " + argSummary
	}
	memory += fmt.Sprintf(" recovered_on_attempt=%d", attempt)
	go func() {
		payload := map[string]interface{}{
			"agent":      agentName,
			"collection": fmt.Sprintf("%s-memory", agentName),
			"content":    memory,
			"metadata": map[string]string{
				"type":    "tool_recovery",
				"tool":    toolName,
				"session": sessionID,
			},
		}
		body, _ := json.Marshal(payload)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(memoryURL, "/")+"/remember", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		_ = resp.Body.Close()
	}()
}
