package tools

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// repoReadTool reads a file or lists a directory in ANY repo the token can reach,
// through the Gitea contents API — so the interlocutor can navigate and analyze
// repos BEYOND the one cloned into its workspace, still read-only. It mirrors how
// get-issue already works (API-based, cross-repo) but for source files: no
// mounting, no clone, the token is the read-only boundary.
type repoReadTool struct{ api *GiteaAPITool }

// NewRepoReadTool builds the cross-repo read tool over a Gitea API client.
func NewRepoReadTool(api *GiteaAPITool) *repoReadTool { return &repoReadTool{api: api} }

func (t *repoReadTool) Name() string { return "repo-read" }

func (t *repoReadTool) Description() string {
	return "Read a file or list a directory in ANY accessible Gitea repo (read-only, cross-repo). Use this for repos not cloned into your workspace, e.g. `repo-read repo=acme/infra path=deploy`."
}

func (t *repoReadTool) Parameters() map[string]string {
	return map[string]string{
		"repo": "owner/repo (e.g. acme/infra)",
		"path": "file or directory path within the repo (empty = repo root)",
		"ref":  "branch, tag, or commit (optional; default: the repo's default branch)",
	}
}

func (t *repoReadTool) Execute(args map[string]interface{}) ToolResult {
	owner, name := t.api.parseRepo(stringifyArg(args, "repo"))
	if name == "" {
		return ToolResult{Error: "repo is required (owner/repo, e.g. acme/infra)"}
	}
	path := strings.Trim(stringifyArg(args, "path"), "/")
	url := fmt.Sprintf("/repos/%s/%s/contents/%s", owner, name, path)
	if ref := strings.TrimSpace(stringifyArg(args, "ref")); ref != "" {
		url += "?ref=" + ref
	}
	resp, status, err := t.api.apiRequest("GET", url, nil)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	if status == 404 {
		return ToolResult{Error: fmt.Sprintf("not found: %s/%s %q — list the parent directory first (repo-read with the enclosing path)", owner, name, path)}
	}
	if status >= 400 {
		return ToolResult{Error: fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(resp)))}
	}
	// A directory returns a JSON array; a file returns a JSON object.
	if strings.HasPrefix(strings.TrimSpace(string(resp)), "[") {
		return ToolResult{Output: formatRepoDir(owner, name, path, resp)}
	}
	return formatRepoFile(resp)
}

func formatRepoDir(owner, name, path string, resp []byte) string {
	var entries []map[string]interface{}
	_ = json.Unmarshal(resp, &entries)
	type ent struct{ name, typ string }
	es := make([]ent, 0, len(entries))
	for _, x := range entries {
		es = append(es, ent{name: fmt.Sprint(x["name"]), typ: fmt.Sprint(x["type"])})
	}
	// Directories first, then files, each alphabetical — same shape as list-dir.
	sort.Slice(es, func(i, j int) bool {
		if (es[i].typ == "dir") != (es[j].typ == "dir") {
			return es[i].typ == "dir"
		}
		return es[i].name < es[j].name
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%s/%s /%s (%d entries):\n", owner, name, path, len(es))
	for _, x := range es {
		suffix := ""
		if x.typ == "dir" {
			suffix = "/"
		}
		fmt.Fprintf(&b, "  %s%s\n", x.name, suffix)
	}
	return b.String()
}

func formatRepoFile(resp []byte) ToolResult {
	var obj map[string]interface{}
	if err := json.Unmarshal(resp, &obj); err != nil {
		return ToolResult{Error: "unexpected contents response from Gitea"}
	}
	content, _ := obj["content"].(string)
	if enc, _ := obj["encoding"].(string); enc == "base64" {
		dec, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return ToolResult{Error: "failed to decode file content"}
		}
		return ToolResult{Output: string(dec)}
	}
	return ToolResult{Output: content}
}
