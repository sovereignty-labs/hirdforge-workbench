package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/tools/scm"
)

func runGit(dir string, args []string, timeout time.Duration) ToolResult {
	return runGitExtraEnv(dir, args, nil, timeout)
}

// runGitExtraEnv is runGit with extra child-environment entries (e.g. a temp
// GIT_ASKPASS helper that echoes the forge token). The token must travel
// through the child's environment, NEVER through argv: argv is world-readable
// in /proc/<pid>/cmdline, so a credentialed URL on the command line leaks the
// token to every other process on the host while the git call runs.
func runGitExtraEnv(dir string, args []string, extraEnv []string, timeout time.Duration) ToolResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(ChildEnv("GIT_TERMINAL_PROMPT=0"), extraEnv...)
	out, err := cmd.CombinedOutput()
	output := string(out)
	if ctx.Err() == context.DeadlineExceeded {
		return ToolResult{Output: output, Error: "git command timed out"}
	}
	if err != nil {
		return ToolResult{Output: output, Error: err.Error()}
	}
	return ToolResult{Output: output}
}

type GitCloneTool struct {
	WorkDir   string
	GiteaURL  string
	Token     string
	AgentName string
	MemoryURL string
	SCM       scm.SCM // optional; when set, GiteaURL is ignored for URL building
}

func NewGitCloneTool(workDir, giteaURL, token, agentName, memoryURL string) *GitCloneTool {
	return &GitCloneTool{
		WorkDir:   workDir,
		GiteaURL:  giteaURL,
		Token:     resolveGiteaToken(token),
		AgentName: strings.TrimSpace(agentName),
		MemoryURL: memoryURL,
	}
}

// NewGitCloneToolWithSCM is like NewGitCloneTool but accepts an scm.SCM
// implementation instead of a raw Gitea URL. The SCM is used for URL building;
// the GiteaURL field is ignored when SCM is non-nil.
func NewGitCloneToolWithSCM(workDir string, s scm.SCM, token, agentName, memoryURL string) *GitCloneTool {
	return &GitCloneTool{
		WorkDir:   workDir,
		Token:     resolveGiteaToken(token),
		AgentName: strings.TrimSpace(agentName),
		MemoryURL: memoryURL,
		SCM:       s,
	}
}

func (t *GitCloneTool) Name() string { return "git-clone" }

func (t *GitCloneTool) Description() string {
	return "Clone a Gitea repository into the workspace, or pull latest if already cloned. Optionally checkout a specific branch."
}

func (t *GitCloneTool) Parameters() map[string]string {
	return map[string]string{
		"repo":   "Repository name (e.g. hirdforge) or owner/repo",
		"branch": "Branch to checkout (optional, defaults to default branch)",
	}
}

func (t *GitCloneTool) Execute(args map[string]interface{}) ToolResult {
	repo, ok := args["repo"].(string)
	if !ok || repo == "" {
		return ToolResult{Error: "repo is required"}
	}
	branch, _ := args["branch"].(string)

	repoName, err := validateRepoName(repo)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}
	repoDir, err := cloneRepoDir(t.WorkDir, repoName)
	if err != nil {
		return ToolResult{Error: err.Error()}
	}

	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil {
		if res := runGit(repoDir, []string{"git", "fetch", "--all"}, 60*time.Second); res.Error != "" {
			return res
		}
		if branch != "" {
			runGit(repoDir, []string{"git", "checkout", branch}, 10*time.Second)
			if res := runGit(repoDir, []string{"git", "pull", "origin", branch}, 60*time.Second); res.Error != "" {
				return res
			}
		} else {
			if res := runGit(repoDir, []string{"git", "pull"}, 60*time.Second); res.Error != "" {
				return res
			}
		}
		return ToolResult{Output: fmt.Sprintf("updated %s in %s", repo, repoDir)}
	}

	if err := os.RemoveAll(repoDir); err != nil {
		return ToolResult{Error: fmt.Sprintf("failed to clean workspace directory %s: %s", repoDir, err)}
	}

	cloneURL := t.buildURL(repo)
	gitEnv := t.authEnv()
	defer removeForgeAuthHelper(gitEnv)
	cmdArgs := []string{"git", "clone"}
	if branch != "" {
		cmdArgs = append(cmdArgs, "-b", branch)
	}
	cmdArgs = append(cmdArgs, cloneURL, repoDir)

	if res := runGitExtraEnv(t.WorkDir, cmdArgs, gitEnv, 120*time.Second); res.Error != "" {
		if cloneTargetExistsError(res) {
			return ToolResult{Error: "Error: workspace already contains files. Run `exec: rm -rf /workspace/*` to clean, then retry git-clone."}
		}
		// If directory exists but clone failed (stale/corrupt workspace), remove and retry once
		if _, statErr := os.Stat(repoDir); statErr == nil {
			_ = os.RemoveAll(repoDir)
			if res2 := runGitExtraEnv(t.WorkDir, cmdArgs, gitEnv, 120*time.Second); res2.Error != "" {
				if cloneTargetExistsError(res2) {
					return ToolResult{Error: "Error: workspace already contains files. Run `exec: rm -rf /workspace/*` to clean, then retry git-clone."}
				}
				return res2
			}
		} else {
			return res
		}
	}

	runGit(repoDir, []string{"git", "config", "user.email", "agent@valhalla.local"}, 5*time.Second)
	runGit(repoDir, []string{"git", "config", "user.name", "Valhalla Agent"}, 5*time.Second)
	t.ensureCredentialedOrigin(repoDir, repo)

	return ToolResult{Output: t.appendRepoContext(repo, fmt.Sprintf("cloned %s to %s", repo, repoDir))}
}

func (t *GitCloneTool) AppendProjectAwareness(repo string, output string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return output
	}
	repoName, err := validateRepoName(repo)
	if err != nil {
		return output
	}
	repoDir, err := cloneRepoDir(t.WorkDir, repoName)
	if err != nil {
		return output
	}
	structureSection := buildProjectAwarenessSection(repoDir)
	activitySection := t.buildRecentActivitySection(repo)
	if structureSection == "" && activitySection == "" {
		return output
	}
	var b strings.Builder
	b.WriteString(output)
	if structureSection != "" {
		b.WriteString(structureSection)
	}
	if activitySection != "" {
		b.WriteString(activitySection)
	}
	return b.String()
}

func (t *GitCloneTool) appendRepoContext(repo, output string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" || strings.TrimSpace(t.MemoryURL) == "" || strings.TrimSpace(t.AgentName) == "" {
		return output
	}
	contextSection, err := t.fetchRepoContext(repo)
	if err != nil || contextSection == "" {
		return output
	}
	return output + "\n\n" + contextSection
}

func (t *GitCloneTool) fetchRepoContext(repo string) (string, error) {
	owner, name := resolveRepoOwnerName(repo)
	if owner == "" || name == "" {
		return "", nil
	}
	payload := map[string]interface{}{
		"query":       owner + "/" + name,
		"agent":       t.AgentName,
		"limit":       5,
		"collections": []string{t.AgentName, "warband_shared"},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(t.MemoryURL, "/")+"/query", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("http %d", resp.StatusCode)
	}
	var out struct {
		Results []struct {
			Content    string  `json:"content"`
			Similarity float64 `json:"similarity"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	type repoContextResult struct {
		Content    string
		Similarity float64
	}
	results := make([]repoContextResult, 0, len(out.Results))
	for _, item := range out.Results {
		content := strings.TrimSpace(item.Content)
		if content == "" || item.Similarity <= 0.5 {
			continue
		}
		results = append(results, repoContextResult{Content: content, Similarity: item.Similarity})
	}
	if len(results) == 0 {
		return "", nil
	}
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Similarity > results[j].Similarity
	})
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n\n[REPO CONTEXT] Relevant knowledge about %s/%s:\n", owner, name))
	for _, item := range results {
		b.WriteString("- ")
		b.WriteString(item.Content)
		b.WriteString("\n")
	}
	return b.String(), nil
}

func (t *GitCloneTool) buildRecentActivitySection(repo string) string {
	token := strings.TrimSpace(resolveGiteaToken(t.Token))
	if token == "" {
		return ""
	}
	owner, repoName := resolveRepoOwnerName(repo)
	if owner == "" || repoName == "" {
		return ""
	}
	client := &http.Client{Timeout: 3 * time.Second}
	base := "http://gitea-http.gitea.svc.cluster.local:3000/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repoName)

	type prItem struct {
		Number   int    `json:"number"`
		Title    string `json:"title"`
		Merged   bool   `json:"merged"`
		MergedAt string `json:"merged_at"`
	}
	var prs []prItem
	if err := fetchGiteaJSON(client, token, base+"/pulls?state=closed&sort=updated&limit=5", &prs); err != nil {
		return ""
	}

	type issueLabel struct {
		Name string `json:"name"`
	}
	type issueItem struct {
		Number      int               `json:"number"`
		Title       string            `json:"title"`
		Labels      []issueLabel      `json:"labels"`
		PullRequest map[string]string `json:"pull_request"`
	}
	var issues []issueItem
	if err := fetchGiteaJSON(client, token, base+"/issues?state=open&sort=updated&limit=5", &issues); err != nil {
		return ""
	}

	var mergedLines []string
	for _, pr := range prs {
		if !pr.Merged && strings.TrimSpace(pr.MergedAt) == "" {
			continue
		}
		mergedLines = append(mergedLines, fmt.Sprintf("    #%d %s", pr.Number, strings.TrimSpace(pr.Title)))
		if len(mergedLines) == 5 {
			break
		}
	}

	var issueLines []string
	for _, issue := range issues {
		if len(issue.PullRequest) > 0 {
			continue
		}
		labels := make([]string, 0, len(issue.Labels))
		for _, label := range issue.Labels {
			name := strings.TrimSpace(label.Name)
			if name != "" {
				labels = append(labels, name)
			}
		}
		if len(labels) > 0 {
			issueLines = append(issueLines, fmt.Sprintf("    #%d %s (%s)", issue.Number, strings.TrimSpace(issue.Title), strings.Join(labels, ", ")))
		} else {
			issueLines = append(issueLines, fmt.Sprintf("    #%d %s", issue.Number, strings.TrimSpace(issue.Title)))
		}
		if len(issueLines) == 5 {
			break
		}
	}

	if len(mergedLines) == 0 && len(issueLines) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\n---\nRecent activity:\n")
	b.WriteString("  Merged PRs:\n")
	if len(mergedLines) == 0 {
		b.WriteString("    (none)\n")
	} else {
		b.WriteString(strings.Join(mergedLines, "\n"))
		b.WriteString("\n")
	}
	b.WriteString("\n  Open issues:\n")
	if len(issueLines) == 0 {
		b.WriteString("    (none)\n")
	} else {
		b.WriteString(strings.Join(issueLines, "\n"))
		b.WriteString("\n")
	}
	b.WriteString("---")
	return b.String()
}

func fetchGiteaJSON(client *http.Client, token, rawURL string, out interface{}) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// awarenessWalkBounds keep the pure-Go project-awareness scan bounded on big
// trees: at most 200k walked entries (the count may under-report past that) and
// per-file line counting capped at 1 MB and 200k lines.
const (
	awarenessMaxWalkEntries = 200000
	awarenessMaxLineFile    = 1 << 20
	awarenessMaxLineCount   = 200000
)

// awarenessLargeFileExts are the extensions the "largest source files" section
// counts lines for (matching the old find -name '*.go' -o '*.py' -o '*.js'
// -o '*.yaml' pipeline).
var awarenessLargeFileExts = map[string]bool{".go": true, ".py": true, ".js": true, ".yaml": true}

// awarenessFileStat is one file's contribution to the awareness summary.
// RelPath uses forward slashes on every OS so output is identical on Linux,
// macOS, and Windows.
type awarenessFileStat struct {
	RelPath string
	Ext     string
	Lines   int
}

// scanRepoFiles walks dir with filepath.WalkDir (pure Go — no sh/find/sed/wc,
// so the scan works on stock Windows) and returns total regular files plus
// per-file stats for the largest-source-files section. It skips .git/ entirely,
// keeps to at most awarenessMaxWalkEntries visited entries (including
// directories and non-regular files), and never reads more than
// awarenessMaxLineFile bytes per file. A walk error (permission denied,
// vanished tree) returns what was collected so far.
func scanRepoFiles(dir string) (int, []awarenessFileStat) {
	return scanRepoFilesBounded(dir, awarenessMaxWalkEntries)
}

func scanRepoFilesBounded(dir string, maxEntries int) (int, []awarenessFileStat) {
	if maxEntries <= 0 {
		return 0, nil
	}
	visited := 0
	total := 0
	var stats []awarenessFileStat
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
				return nil // skip unreadable entries; anything else aborts
			}
			return err
		}
		if visited >= maxEntries {
			return fs.SkipAll
		}
		visited++
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			if visited >= maxEntries {
				return fs.SkipAll
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		total++
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			rel = d.Name()
		}
		relPath := filepath.ToSlash(rel)
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(d.Name())), ".")
		if !awarenessLargeFileExts["."+ext] {
			stats = append(stats, awarenessFileStat{RelPath: relPath, Ext: ext})
			return nil
		}
		fi, statErr := d.Info()
		if statErr != nil || fi.Size() > awarenessMaxLineFile {
			stats = append(stats, awarenessFileStat{RelPath: relPath, Ext: ext})
			return nil
		}
		lines := countFileLines(path)
		stats = append(stats, awarenessFileStat{RelPath: relPath, Ext: ext, Lines: lines})
		return nil
	})
	return total, stats
}

// countFileLines counts newline-terminated lines in a file (a final partial
// line counts too), stopping at awarenessMaxLineFile bytes read or
// awarenessMaxLineCount lines. It counts newlines with a bounded read loop
// instead of bufio.Scanner so there is no per-line length limit: minified
// files (e.g. bundled web/dist/*.js with a single huge line) count accurately
// instead of failing with ErrTooLong. Read errors yield the count so far.
func countFileLines(path string) int {
	return countFileLinesBounded(path, awarenessMaxLineFile, awarenessMaxLineCount)
}

func countFileLinesBounded(path string, maxBytes int64, maxLines int) int {
	if maxBytes <= 0 || maxLines <= 0 {
		return 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	r := io.LimitReader(f, maxBytes)
	const readBufSize = 32 << 10
	buf := make([]byte, readBufSize)
	count := 0
	lastByte := byte(0)
	sawBytes := false
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			sawBytes = true
			count += bytes.Count(buf[:n], []byte{'\n'})
			lastByte = buf[n-1]
			if count >= maxLines {
				// A 32 KiB read chunk can overshoot the cap by up to 32,768
				// lines, so clamp instead of returning the raw count.
				return maxLines
			}
		}
		if readErr != nil {
			break
		}
	}
	if sawBytes && lastByte != '\n' && count < maxLines {
		count++
	}
	return count
}

// extCount is a per-extension file tally for the file summary line.
type extCount struct {
	ext   string
	count int
}

// tallyFileExtensions counts fileStats by extension, most-common first; ties
// break alphabetically so output is deterministic. The dot-less extension of
// a dotfile is its whole name. Extensionless files (Makefile, Dockerfile,
// LICENSE) have Ext == "" and are skipped here so they roll into the
// "N other" remainder instead of rendering as a bare ".".
func tallyFileExtensions(stats []awarenessFileStat) []extCount {
	counts := map[string]int{}
	for _, s := range stats {
		if s.Ext == "" {
			continue
		}
		counts[s.Ext]++
	}
	out := make([]extCount, 0, len(counts))
	for ext, count := range counts {
		out = append(out, extCount{ext: ext, count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].count != out[j].count {
			return out[i].count > out[j].count
		}
		return out[i].ext < out[j].ext
	})
	return out
}

func buildProjectAwarenessSection(repoDir string) string {
	totalFiles, fileStats := scanRepoFiles(repoDir)

	// Recent commits keep using git directly (no shell wrapper): identical
	// output on every OS and no `sh` dependency on Windows.
	recentCommitsOutput := ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	cmd := exec.CommandContext(ctx, "git", "log", "--oneline", "-5")
	cmd.Dir = repoDir
	cmd.Env = ChildEnv()
	var commitBuf bytes.Buffer
	cmd.Stdout = &commitBuf
	if runErr := cmd.Run(); runErr == nil && ctx.Err() == nil {
		recentCommitsOutput = commitBuf.String()
	}
	cancel()

	var sections []string
	if filesLine := formatFileSummary(totalFiles, tallyFileExtensions(fileStats)); filesLine != "" {
		sections = append(sections, "  "+filesLine)
	}
	if largeFilesSection := formatLargeFilesSection(fileStats); largeFilesSection != "" {
		sections = append(sections, "\n  Largest source files:\n"+largeFilesSection)
	}
	if commitsSection := formatRecentCommitsSection(recentCommitsOutput); commitsSection != "" {
		sections = append(sections, "\n  Recent commits:\n"+commitsSection)
	}
	if len(sections) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\n---\nProject structure:\n")
	for _, section := range sections {
		b.WriteString(section)
		b.WriteString("\n")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "ARCHITECTURE.md")); err == nil {
		b.WriteString("\n  Read ARCHITECTURE.md for full codebase map.\n")
	}
	b.WriteString("---")
	return b.String()
}

// formatFileSummary renders the "Files: N (…)" line. extCounts is a count per
// extension (as produced by tallyFileExtensions), already ordered most-common
// first; the top four are shown and the remainder collapsed into "N other".
func formatFileSummary(totalFiles int, extCounts []extCount) string {
	if totalFiles <= 0 {
		return ""
	}
	parts := make([]string, 0, len(extCounts)+1)
	shownCount := 0
	for i, item := range extCounts {
		if i >= 4 {
			break
		}
		shownCount += item.count
		parts = append(parts, fmt.Sprintf("%d .%s", item.count, item.ext))
	}
	if otherCount := totalFiles - shownCount; otherCount > 0 {
		parts = append(parts, fmt.Sprintf("%d other", otherCount))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Files: %d", totalFiles)
	}
	return fmt.Sprintf("Files: %d (%s)", totalFiles, strings.Join(parts, ", "))
}

// formatLargeFilesSection renders the top-ten line-counted source files as
// "    <path> (<n> lines)", sorted by line count descending with ties broken
// by RelPath ascending so output is deterministic.
func formatLargeFilesSection(stats []awarenessFileStat) string {
	sorted := append([]awarenessFileStat(nil), stats...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Lines != sorted[j].Lines {
			return sorted[i].Lines > sorted[j].Lines
		}
		return sorted[i].RelPath < sorted[j].RelPath
	})
	var lines []string
	for _, s := range sorted {
		if len(lines) >= 10 {
			break
		}
		if s.Lines <= 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("    %s (%d lines)", s.RelPath, s.Lines))
	}
	return strings.Join(lines, "\n")
}

func formatRecentCommitsSection(recentCommitsOutput string) string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(recentCommitsOutput), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, "    "+line)
	}
	return strings.Join(lines, "\n")
}

func (t *GitCloneTool) buildURL(repo string) string {
	if t.SCM != nil {
		owner, name := resolveRepoOwnerName(repo)
		return t.SCM.CloneURL(owner, name)
	}
	base := strings.TrimRight(t.GiteaURL, "/")
	owner, name := resolveRepoOwnerName(repo)
	// The token is NEVER embedded in the URL: the URL travels in argv and would
	// otherwise land in /proc/<pid>/cmdline and .git/config. When a token is
	// set, authEnv() supplies it through a temp GIT_ASKPASS helper instead.
	return fmt.Sprintf("%s/%s/%s.git", base, owner, name)
}

func (t *GitCloneTool) ensureCredentialedOrigin(repoDir, repo string) {
	t.Token = resolveGiteaToken(t.Token)
	if t.Token == "" {
		return
	}
	giteaHost := hostFromURL(t.GiteaURL)
	if giteaHost == "" {
		return
	}

	originRes := runGit(repoDir, []string{"git", "remote", "get-url", "origin"}, 5*time.Second)
	if originRes.Error != "" {
		return
	}
	originURL := strings.TrimSpace(originRes.Output)
	if originURL == "" {
		return
	}
	if hostFromURL(originURL) != giteaHost {
		return
	}
	if hasURLCredentials(originURL) {
		return
	}

	// Keep the origin tokenless (no token in .git/config or in argv); the
	// credential reaches git at fetch time via the GIT_ASKPASS helper from
	// authEnv() in the child environment, never on disk or on the command line.
	cleanURL := t.buildURL(repo)
	if res := runGit(repoDir, []string{"git", "remote", "set-url", "origin", cleanURL}, 5*time.Second); res.Error != "" {
		log.Printf("git-clone: failed to set origin for %s: %s", repoDir, res.Error)
	}
}

// authEnv returns the child-env entries that authenticate git HTTP(S) calls
// without putting the token in argv or in any on-disk config: GIT_ASKPASS
// points at a helper that echoes the token when git prompts for the password
// of the clone user. The helper is written under dir (the work directory — the
// same filesystem git works on) with 0700 permissions and is removed when the
// clone finishes.
func (t *GitCloneTool) authEnv() []string {
	t.Token = resolveGiteaToken(t.Token)
	return forgeAuthEnv(t.WorkDir, t.Token)
}

// forgeAuthEnv creates a temp GIT_ASKPASS helper script under dir that echoes
// the token when git prompts for the password (and a fixed username when it
// prompts for the username), and returns the child-env entry pointing at it.
// Returns nil (no extra env) when either dir or token is empty, or when the
// helper cannot be created — auth then falls back to git's normal
// (unauthenticated or ambient) path rather than leaking the token elsewhere.
// The caller owns the helper file and must remove it when done (see
// forgeAuthEnvEntry).
func forgeAuthEnv(dir, token string) []string {
	token = strings.TrimSpace(token)
	if dir == "" || token == "" {
		return nil
	}
	return forgeAuthEnvForOS(dir, token, runtime.GOOS)
}

// forgeAuthEnvForOS is forgeAuthEnv with the target OS made explicit so the
// Windows branch is testable from any host.
func forgeAuthEnvForOS(dir, token, goos string) []string {
	token = strings.TrimSpace(token)
	if dir == "" || token == "" {
		return nil
	}
	if goos == "windows" {
		// Under cmd.exe a #!/bin/sh script is just a file named ".git-askpass-*"
		// whose first line is an unknown command: git cannot prompt with it.
		// Windows git shells GIT_ASKPASS helpers through cmd.exe, so write a
		// .cmd batch file instead. The token is embedded in the batch file (not
		// argv, not .git/config) and the file lives only for the clone's
		// lifetime, removed by removeForgeAuthHelper.
		f, err := os.CreateTemp(dir, ".git-askpass-*.cmd")
		if err != nil {
			return nil
		}
		name := f.Name()
		script := forgeAskPassCmdScript(token)
		if _, err := f.WriteString(script); err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return nil
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(name)
			return nil
		}
		return []string{"GIT_ASKPASS=" + name}
	}
	f, err := os.CreateTemp(dir, ".git-askpass-*")
	if err != nil {
		return nil
	}
	name := f.Name()
	safeToken := strings.ReplaceAll(token, "'", `'"'"'`)
	script := "#!/bin/sh\ncase \"$1\" in\n*[Uu]sername*) printf 'warband\\n' ;;\n*) printf '%s\\n' '" + safeToken + "' ;;\nesac\n"
	if _, err := f.WriteString(script); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return nil
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return nil
	}
	if err := os.Chmod(name, 0o700); err != nil {
		_ = os.Remove(name)
		return nil
	}
	return []string{"GIT_ASKPASS=" + name}
}

// forgeAskPassCmdScript renders the Windows cmd.exe GIT_ASKPASS batch file:
// git passes the prompt type as %1 (e.g. "Username for ..."); the batch echoes
// a fixed username for username prompts and the forge token otherwise. The
// token is escaped for cmd's echo: `^` is the escape character and any other
// metacharacter gets a literal caret prefix.
func forgeAskPassCmdScript(token string) string {
	escaped := make([]rune, 0, len(token)+8)
	for _, r := range token {
		switch r {
		case '&', '|', '<', '>', '^', '%', '(', ')':
			escaped = append(escaped, '^', r)
		default:
			escaped = append(escaped, r)
		}
	}
	safe := string(escaped)
	var b strings.Builder
	b.WriteString("@echo off\r\n")
	b.WriteString("echo %1 | findstr /i \"username\" >nul && (\r\n")
	b.WriteString("  echo warband\r\n")
	b.WriteString(") || (\r\n")
	b.WriteString("  echo " + safe + "\r\n")
	b.WriteString(")\r\n")
	return b.String()
}

// removeForgeAuthHelper deletes the GIT_ASKPASS helper named by a
// forgeAuthEnv entry, if any.
func removeForgeAuthHelper(env []string) {
	for _, kv := range env {
		if name, ok := strings.CutPrefix(kv, "GIT_ASKPASS="); ok && name != "" {
			_ = os.Remove(name)
		}
	}
}

func hostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func hasURLCredentials(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return u.User != nil
}

func cloneTargetExistsError(res ToolResult) bool {
	text := strings.ToLower(strings.TrimSpace(res.Output + "\n" + res.Error))
	return strings.Contains(text, "already exists and is not an empty directory")
}

func validateStagedFilesForCommit(repoDir string) error {
	if _, err := exec.LookPath("python3"); err != nil {
		return nil
	}

	stagedRes := runGit(repoDir, []string{"git", "diff", "--cached", "--name-only"}, 10*time.Second)
	if stagedRes.Error != "" {
		return nil
	}
	for _, file := range strings.Split(stagedRes.Output, "\n") {
		file = strings.TrimSpace(file)
		if file == "" || strings.HasPrefix(file, ".git/") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(file))
		switch ext {
		case ".py", ".yaml", ".yml", ".json":
		default:
			continue
		}
		absPath := filepath.Join(repoDir, file)
		info, err := os.Stat(absPath)
		if err != nil || info.IsDir() {
			continue
		}
		if binary, err := fileLooksBinary(absPath); err == nil && binary {
			continue
		}

		errOutput, failed, timedOut := runFileValidation(repoDir, file, ext)
		if timedOut {
			continue
		}
		if failed {
			if errOutput == "" {
				errOutput = "validation failed with no output"
			}
			return fmt.Errorf("commit blocked: syntax error in %s:\n%s\nfix the error and try git-commit again", file, errOutput)
		}
	}
	return nil
}

func runFileValidation(repoDir, file, ext string) (errOutput string, failed bool, timedOut bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	switch ext {
	case ".py":
		cmd = exec.CommandContext(ctx, "python3", "-m", "py_compile", file)
	case ".yaml", ".yml":
		cmd = exec.CommandContext(ctx, "python3", "-c", "import yaml,sys; yaml.safe_load(open(sys.argv[1]))", file)
	case ".json":
		cmd = exec.CommandContext(ctx, "python3", "-c", "import json,sys; json.load(open(sys.argv[1]))", file)
	default:
		return "", false, false
	}
	cmd.Dir = repoDir
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return "", false, true
	}
	if err != nil {
		return strings.TrimSpace(string(out)), true, false
	}
	return "", false, false
}

func fileLooksBinary(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if n <= 0 {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) >= 0, nil
}

// GitCommitNoChangesPrefix marks a git-commit result where staging found no
// changes. The agent loop keys off this prefix to treat the no-op as a wobble
// signal (M6 re-anchor) rather than letting the model read "nothing to commit"
// as a completed commit — the exact misread the P2.0 baseline exposed.
const GitCommitNoChangesPrefix = "No changes to commit"

// workspaceRepoDirs lists the immediate subdirectories of workDir that are git
// repositories. Used to coach a model that guessed a wrong repo path.
func workspaceRepoDirs(workDir string) []string {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return nil
	}
	var repos []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(workDir, e.Name(), ".git")); err == nil {
			repos = append(repos, e.Name())
		}
	}
	sort.Strings(repos)
	return repos
}

// RepoNotFoundMessage builds a self-correcting error for a repo argument that
// does not resolve. Naming the repositories that ARE present turns the single
// most common observed builder failure — guessing a plausible-but-wrong repo
// path (e.g. "bench/builder/fixture" instead of "benchfixture") — from a
// dead-end into a coached retry.
func RepoNotFoundMessage(workDir, repo string) string {
	repos := workspaceRepoDirs(workDir)
	switch len(repos) {
	case 0:
		return fmt.Sprintf("repo %q not found in the workspace, and no git repository is present — clone it first.", repo)
	case 1:
		return fmt.Sprintf("repo %q not found in the workspace. The workspace contains exactly one repository: %q. Retry with repo: %q.", repo, repos[0], repos[0])
	default:
		return fmt.Sprintf("repo %q not found in the workspace. Available repositories: %s. Retry with one of these.", repo, strings.Join(quoteAll(repos), ", "))
	}
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strconv.Quote(s)
	}
	return out
}

// isGitRepo reports whether dir contains a .git entry (dir, or a file for
// worktrees/submodules).
func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// resolveRepoDir finds the git repository a git tool should operate on, handling
// BOTH workspace layouts: the benchmark clones into a subdir (workDir/<repo>);
// the production sandbox clones the repo AT the workspace root (workDir itself is
// the repo, e.g. /work/repo). Without this, a model that passes repo="<name>"
// against a root-layout workspace gets "repo not found" and cannot commit — the
// exact bug the first live dogfood surfaced. Prefers an exact subdir match, then
// falls back to the workspace root.
func resolveRepoDir(workDir, repo string) (string, bool) {
	if r := strings.TrimSpace(repo); r != "" && r != "." {
		if cand := filepath.Join(workDir, r); isGitRepo(cand) {
			return cand, true
		}
	}
	if isGitRepo(workDir) {
		return workDir, true
	}
	return "", false
}

type GitCommitTool struct {
	WorkDir   string
	GiteaURL  string
	Token     string
	AgentName string
	SCM       scm.SCM // optional; when set, GiteaURL is ignored for URL building
}

func NewGitCommitTool(workDir, giteaURL, token, agentName string) *GitCommitTool {
	return &GitCommitTool{
		WorkDir:   workDir,
		GiteaURL:  giteaURL,
		Token:     resolveGiteaToken(token),
		AgentName: strings.TrimSpace(agentName),
	}
}

// NewGitCommitToolWithSCM is like NewGitCommitTool but accepts an scm.SCM
// implementation instead of a raw Gitea URL.
func NewGitCommitToolWithSCM(workDir string, s scm.SCM, token, agentName string) *GitCommitTool {
	return &GitCommitTool{
		WorkDir:   workDir,
		Token:     resolveGiteaToken(token),
		AgentName: strings.TrimSpace(agentName),
		SCM:       s,
	}
}

func (t *GitCommitTool) Name() string { return "git-commit" }

func (t *GitCommitTool) Description() string {
	return "Stage all changes, commit with a message, and push. Optionally create and push to a new branch."
}

func (t *GitCommitTool) Parameters() map[string]string {
	return map[string]string{
		"repo":    "Repository directory name in workspace (e.g. hirdforge)",
		"message": "Commit message",
		"branch":  "Branch to create/push to (optional, pushes to current branch if omitted)",
	}
}

func (t *GitCommitTool) Execute(args map[string]interface{}) ToolResult {
	repo, ok := args["repo"].(string)
	if !ok || repo == "" {
		return ToolResult{Error: "repo is required"}
	}
	message, ok := args["message"].(string)
	if !ok || message == "" {
		return ToolResult{Error: "message is required"}
	}
	branch, _ := args["branch"].(string)

	repoDir, ok := resolveRepoDir(t.WorkDir, repo)
	if !ok {
		return ToolResult{Error: RepoNotFoundMessage(t.WorkDir, repo)}
	}

	// In the Cortex sandbox the agent is pre-checked-out on the work branch
	// ("agent/<task>") and the collect step observes the PR on exactly that ref.
	// A local model routinely invents a DIVERGENT branch — "Builder/feat-*", or a
	// truncated "agent/hf-<short>" — which git-commit would then create and push,
	// producing a PR the collect step cannot find (no_pr). When we are already on
	// a work branch, ignore any divergent branch arg and commit to the branch we
	// are on. This makes the build robust regardless of the model's branch choice.
	if cur := currentGitBranch(repoDir); strings.HasPrefix(cur, "agent/") && branch != "" && branch != cur {
		log.Printf("git-commit: on work branch %q — ignoring divergent branch arg %q", cur, branch)
		branch = ""
	}

	// Only rewrite origin to a tokenless URL when we can actually build a
	// valid one. Token alone is insufficient: the token is resolved from the
	// environment (e.g. /vault/secrets/gitea-token), so with an empty GiteaURL
	// buildPushURL yields a hostless "http:///owner/repo.git" that clobbers a
	// working origin and breaks the push. Requiring a real host keeps the tool
	// hermetic when GiteaURL is unset (tests, or a pre-cloned file origin).
	if t.Token != "" && hostFromURL(t.GiteaURL) != "" {
		pushURL := t.buildPushURL(repoDir, repo)
		runGit(repoDir, []string{"git", "remote", "set-url", "origin", pushURL}, 5*time.Second)
	}

	if branch != "" {
		res := runGit(repoDir, []string{"git", "checkout", branch}, 10*time.Second)
		if res.Error != "" {
			if remoteBranchExists(repoDir, branch) {
				res = runGit(repoDir, []string{"git", "fetch", "origin", branch}, 30*time.Second)
				if res.Error != "" {
					return ToolResult{Error: fmt.Sprintf("failed to fetch remote branch %s: %s", branch, res.Error)}
				}
				res = runGit(repoDir, []string{"git", "checkout", "--track", "origin/" + branch}, 10*time.Second)
			} else {
				branch = formatNewBranchName(t.AgentName, branch)
				res = runGit(repoDir, []string{"git", "checkout", "-B", branch}, 10*time.Second)
			}
			if res.Error != "" {
				return ToolResult{Error: fmt.Sprintf("failed to create branch %s: %s", branch, res.Error)}
			}
		}
	}

	if res := runGit(repoDir, []string{"git", "add", "-A"}, 10*time.Second); res.Error != "" {
		log.Printf("git-commit auto-add failed in %s: %s (%s)", repoDir, res.Error, strings.TrimSpace(res.Output))
	}

	statusRes := runGit(repoDir, []string{"git", "status", "--porcelain"}, 10*time.Second)
	if statusRes.Error == "" && strings.TrimSpace(statusRes.Output) == "" {
		return ToolResult{Output: GitCommitNoChangesPrefix + " — nothing was committed and no work was saved. This is NOT done. " +
			"Your edits are not in the '" + repo + "' working tree: either you have not written them yet, or you edited files outside '" + repo + "'. " +
			"Recover: run `exec: git -C " + repo + " status` and `exec: ls " + repo + "`, make sure your changes are in '" + repo + "/', then call git-commit again. Do not report success until git-commit confirms a commit."}
	}
	if err := validateStagedFilesForCommit(repoDir); err != nil {
		return ToolResult{Error: err.Error()}
	}
	diffStatRes := runGit(repoDir, []string{"git", "diff", "--cached", "--stat"}, 10*time.Second)
	if diffStatRes.Error != "" {
		log.Printf("git-commit diff --stat failed in %s: %s (%s)", repoDir, diffStatRes.Error, strings.TrimSpace(diffStatRes.Output))
	}
	shortStatRes := runGit(repoDir, []string{"git", "diff", "--cached", "--shortstat"}, 10*time.Second)
	if shortStatRes.Error != "" {
		log.Printf("git-commit diff --shortstat failed in %s: %s (%s)", repoDir, shortStatRes.Error, strings.TrimSpace(shortStatRes.Output))
	}

	if res := runGit(repoDir, []string{"git", "commit", "-m", message}, 30*time.Second); res.Error != "" {
		return res
	}

	pushArgs := []string{"git", "push", "origin"}
	if branch != "" {
		pushArgs = append(pushArgs, branch)
	} else {
		pushArgs = append(pushArgs, "HEAD")
	}
	// The push authenticates via a temp GIT_ASKPASS helper in the child
	// environment, never a credentialed URL in argv: the token stays out of
	// /proc/<pid>/cmdline and out of .git/config.
	pushEnv := forgeAuthEnv(t.WorkDir, resolveGiteaToken(t.Token))
	defer removeForgeAuthHelper(pushEnv)
	if res := runGitExtraEnv(repoDir, pushArgs, pushEnv, 60*time.Second); res.Error != "" {
		return res
	}

	target := branch
	if target == "" {
		// No branch was passed: git-commit pushed HEAD (the checked-out work
		// branch). Resolve and name it so the caller (create-pr's head) is
		// unambiguous — "current branch" left the model guessing and it invented
		// a wrong branch name, which the collect step could not find.
		target = currentGitBranch(repoDir)
		if target == "" {
			target = "current branch"
		}
	}
	out := fmt.Sprintf("Committed: %s", message)
	if diff := strings.TrimSpace(diffStatRes.Output); diff != "" {
		out += "\n\n" + diff
	}
	if short := strings.TrimSpace(shortStatRes.Output); short != "" {
		out += "\n\n" + short
	}
	out += fmt.Sprintf("\n\nPushed to %s", target)
	return ToolResult{Output: out}
}

func (t *GitCommitTool) Verify(args map[string]interface{}, result ToolResult) error {
	if result.Error != "" || strings.HasPrefix(strings.TrimSpace(result.Output), "Nothing to commit.") {
		return nil
	}

	repo, ok := args["repo"].(string)
	if !ok || repo == "" {
		return fmt.Errorf("git verification failed: repo is required")
	}
	branch, _ := args["branch"].(string)

	repoDir, ok := resolveRepoDir(t.WorkDir, repo)
	if !ok {
		return fmt.Errorf("git verification failed: repo %q not found", repo)
	}
	if branch == "" {
		headRes := runGit(repoDir, []string{"git", "rev-parse", "--abbrev-ref", "HEAD"}, 10*time.Second)
		if headRes.Error != "" {
			return fmt.Errorf("git verification failed: resolve branch: %s", headRes.Error)
		}
		branch = strings.TrimSpace(headRes.Output)
	} else if !remoteBranchExists(repoDir, branch) {
		branch = formatNewBranchName(t.AgentName, branch)
	}
	if branch == "" {
		return fmt.Errorf("git verification failed: branch is empty")
	}

	remoteRes := runGit(repoDir, []string{"git", "ls-remote", "--heads", "origin", branch}, 30*time.Second)
	if remoteRes.Error != "" {
		return fmt.Errorf("git verification failed: %s", remoteRes.Error)
	}
	if strings.TrimSpace(remoteRes.Output) == "" {
		return fmt.Errorf("git verification failed: branch %s not found on origin", branch)
	}

	return nil
}

func (t *GitCommitTool) buildPushURL(repoDir, repo string) string {
	base := strings.TrimRight(t.GiteaURL, "/")
	owner, name := resolveRepoOwnerName(repo)
	// The checked-out repo's origin remote is authoritative: it carries the true
	// owner/name from the clone URL, so a bare "repo" arg (root-layout case) can
	// no longer redirect the push to gitea_admin/<repo>.
	if o, n, ok := originOwnerRepo(repoDir); ok {
		owner, name = o, n
	}
	// Tokenless: the push authenticates via forgeAuthEnv (a temp GIT_ASKPASS
	// helper in the child env), so the token never lands in .git/config or in
	// argv (/proc/<pid>/cmdline).
	return fmt.Sprintf("%s/%s/%s.git", base, owner, name)
}

// validateRepoName extracts the single path segment the clone tool will
// create under the work directory and rejects anything that could escape it or
// break the argv: empty, ".", "..", a leading "-", or any path separator /
// ".." component. "owner/repo" keeps only "repo".
func validateRepoName(repo string) (string, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "", fmt.Errorf("repo is required")
	}
	name := repo
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		name = repo[i+1:]
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("invalid repo %q: name must not be empty, \".\", or \"..\"", repo)
	}
	if strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("invalid repo %q: name must not start with \"-\"", repo)
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid repo %q: name must be a single path segment without path separators or \"..\"", repo)
	}
	return name, nil
}

// cloneRepoDir joins repoName under the work directory and verifies the
// result is strictly INSIDE the work directory (after resolving symlinks of
// both) before any RemoveAll or read touches it. An absolute WorkDir resolves
// to itself, so a symlinked work root still contains the check.
func cloneRepoDir(workDir, repoName string) (string, error) {
	if _, err := validateRepoName(repoName); err != nil {
		return "", err
	}
	repoDir := filepath.Join(workDir, repoName)
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(absWork); rerr == nil {
		absWork = resolved
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(absRepo); rerr == nil {
		absRepo = resolved
	} else if !os.IsNotExist(rerr) {
		return "", rerr
	}
	if !strings.HasPrefix(absRepo, absWork+string(os.PathSeparator)) {
		return "", fmt.Errorf("repo path escapes the workspace: %s", repoName)
	}
	return repoDir, nil
}

func remoteBranchExists(repoDir, branch string) bool {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return false
	}
	res := runGit(repoDir, []string{"git", "ls-remote", "--heads", "origin", branch}, 30*time.Second)
	if res.Error != "" {
		return false
	}
	return strings.TrimSpace(res.Output) != ""
}

func formatNewBranchName(agentName, branch string) string {
	branch = strings.TrimSpace(branch)
	agentName = strings.TrimSpace(agentName)
	if branch == "" || agentName == "" {
		return branch
	}
	// The sandbox checks the agent out on the work branch "agent/<task>" and
	// create-pr opens the PR for exactly that ref. Never rewrite it: renaming it
	// to "<agent>/agent-<task>" pushes a branch create-pr can't find (404).
	if strings.HasPrefix(branch, "agent/") {
		return branch
	}
	prefix := agentName + "/"
	if strings.HasPrefix(branch, prefix) {
		return branch
	}
	branch = strings.TrimLeft(branch, "/")
	branch = strings.ReplaceAll(branch, "/", "-")
	return prefix + branch
}

func resolveRepoOwnerName(repo string) (owner, name string) {
	name = strings.TrimSpace(repo)
	if strings.Contains(name, "/") {
		parts := strings.SplitN(name, "/", 2)
		return parts[0], parts[1]
	}
	owner = strings.TrimSpace(os.Getenv("GITEA_DEFAULT_OWNER"))
	if owner == "" {
		owner = "gitea_admin"
	}
	log.Printf("git tool: repo %q missing owner, defaulting to %q", repo, owner)
	return owner, name
}

// originOwnerRepo reads owner/name from repoDir's origin remote URL. The origin
// is the authoritative identity of the checked-out repo (it comes from the clone
// URL in the dispatch envelope), so it is correct even when the agent refers to
// the repo by a bare directory name like "repo" — the root-layout case that
// otherwise defaults owner to "gitea_admin" and pushes to the wrong namespace.
func originOwnerRepo(repoDir string) (owner, name string, ok bool) {
	if strings.TrimSpace(repoDir) == "" {
		return "", "", false
	}
	res := runGit(repoDir, []string{"git", "config", "--get", "remote.origin.url"}, 5*time.Second)
	if res.Error != "" {
		return "", "", false
	}
	return parseOwnerRepoFromURL(res.Output)
}

// parseOwnerRepoFromURL extracts the trailing "<owner>/<name>" from a git remote
// URL. Handles https/http (with or without embedded credentials) and the
// scp-like "git@host:owner/repo.git" form.
func parseOwnerRepoFromURL(raw string) (owner, name string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:] // strip embedded credentials (and scp user@)
	}
	// For the scp-like form the host and path are separated by ':' rather than
	// '/'. Normalise so the path segments split uniformly.
	s = strings.Replace(s, ":", "/", 1)
	parts := strings.Split(strings.Trim(s, "/"), "/")
	// parts[0] is the host; the last two segments are owner/name.
	if len(parts) < 3 {
		return "", "", false
	}
	name = strings.TrimSuffix(parts[len(parts)-1], ".git")
	owner = parts[len(parts)-2]
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(name) == "" {
		return "", "", false
	}
	return owner, name, true
}

type GitDiffTool struct {
	WorkDir string
}

func NewGitDiffTool(workDir string) *GitDiffTool {
	return &GitDiffTool{WorkDir: workDir}
}

func (t *GitDiffTool) Name() string { return "git-diff" }

func (t *GitDiffTool) Description() string {
	return "Show the diff of changes in a repository. Compare working directory, staged changes, or a branch against main."
}

func (t *GitDiffTool) Parameters() map[string]string {
	return map[string]string{
		"repo":   "Repository directory name in workspace",
		"branch": "Compare this branch against main/master (optional — if omitted, shows uncommitted changes)",
	}
}

func (t *GitDiffTool) Execute(args map[string]interface{}) ToolResult {
	repo, ok := args["repo"].(string)
	if !ok || repo == "" {
		return ToolResult{Error: "repo is required"}
	}
	branch, _ := args["branch"].(string)

	repoDir, ok := resolveRepoDir(t.WorkDir, repo)
	if !ok {
		return ToolResult{Error: RepoNotFoundMessage(t.WorkDir, repo)}
	}

	// Fetch all remote refs so branch comparisons work
	runGit(repoDir, []string{"git", "fetch", "origin"}, 60*time.Second)
	if branch != "" {
		diffArgs := []string{"git", "diff", "origin/main...origin/" + branch}
		res := runGit(repoDir, diffArgs, 30*time.Second)
		if res.Error != "" {
			diffArgs = []string{"git", "diff", "origin/master...origin/" + branch}
			res = runGit(repoDir, diffArgs, 30*time.Second)
		}
		if res.Error != "" {
			return res
		}
		if strings.TrimSpace(res.Output) == "" {
			return ToolResult{Output: fmt.Sprintf("no differences between main and %s", branch)}
		}
		return res
	}

	res := runGit(repoDir, []string{"git", "diff", "HEAD"}, 30*time.Second)
	if res.Error != "" {
		res = runGit(repoDir, []string{"git", "diff"}, 30*time.Second)
	}
	if res.Error != "" {
		return res
	}
	if strings.TrimSpace(res.Output) == "" {
		return ToolResult{Output: "no uncommitted changes"}
	}
	return res
}
