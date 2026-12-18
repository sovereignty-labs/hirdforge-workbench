package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// truncateUTF8 truncates s to at most maxBytes without ever cutting a
// multi-byte rune in half: when the cut lands mid-rune it backs off to the
// previous rune boundary, so CJK/emoji tool output never produces invalid
// UTF-8 (P2-2, Audit #7). The result is at most maxBytes; when s is valid
// UTF-8, so is the truncation.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

type ReviewContextTracker struct {
	mu          sync.Mutex
	agentName   string
	gatewayURL  string
	idleTimeout time.Duration
	state       agentWorkspaceState
	lastPRTouch time.Time
	stopCh      chan struct{}
	prLookup    func(*PrRef) bool
}

func NewReviewContextTracker(agentName, gatewayURL string, idleTimeout time.Duration) *ReviewContextTracker {
	tracker := &ReviewContextTracker{
		agentName:   agentName,
		gatewayURL:  strings.TrimSpace(gatewayURL),
		idleTimeout: idleTimeout,
		stopCh:      make(chan struct{}),
		prLookup:    func(*PrRef) bool { return false },
	}
	go tracker.runIdleLoop()
	return tracker
}

func (t *ReviewContextTracker) Stop() {
	if t == nil {
		return
	}
	close(t.stopCh)
}

func (t *ReviewContextTracker) SetPRLookup(fn func(*PrRef) bool) {
	if t == nil || fn == nil {
		return
	}
	t.mu.Lock()
	t.prLookup = fn
	t.mu.Unlock()
}

func (t *ReviewContextTracker) UpdateFromTool(toolName string, args map[string]interface{}, result toolpkg.ToolResult) {
	if t == nil || result.Error != "" {
		return
	}
	ref, reviewFile, matched := t.capture(toolName, args)
	if !matched {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastPRTouch = time.Now()
	changed := false
	if ref != nil {
		if t.state.CurrentPR == nil || *t.state.CurrentPR != *ref {
			refCopy := *ref
			t.state.CurrentPR = &refCopy
			t.state.CurrentReviewFile = ""
			changed = true
		}
	}
	if reviewFile != "" && strings.TrimSpace(t.state.CurrentReviewFile) != reviewFile {
		t.state.CurrentReviewFile = reviewFile
		changed = true
	}
	if changed {
		t.emitLocked()
	}
}

func (t *ReviewContextTracker) ClearIfTaskWithoutPR(content string) {
	if t == nil || taskMentionsPR(content) {
		return
	}
	t.clear()
}

func (t *ReviewContextTracker) shouldClearForIdle() bool {
	if t == nil || t.idleTimeout <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.CurrentPR == nil || t.lastPRTouch.IsZero() {
		return false
	}
	return time.Since(t.lastPRTouch) >= t.idleTimeout
}

func (t *ReviewContextTracker) runIdleLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if t.shouldClearForIdle() {
				t.clear()
			}
		case <-t.stopCh:
			return
		}
	}
}

func (t *ReviewContextTracker) clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.CurrentPR == nil && t.state.CurrentReviewFile == "" {
		return
	}
	t.state.CurrentPR = nil
	t.state.CurrentReviewFile = ""
	t.lastPRTouch = time.Time{}
	t.emitLocked()
}

func (t *ReviewContextTracker) capture(toolName string, args map[string]interface{}) (*PrRef, string, bool) {
	toolName = strings.TrimSpace(strings.ToLower(toolName))
	if toolName == "" {
		return nil, "", false
	}
	if toolName == "http" {
		return parseGatewayPRRequest(args)
	}
	if ref, reviewFile, ok := directPRToolContext(toolName, args); ok {
		return ref, reviewFile, true
	}
	if !ambiguousPRTool(toolName) {
		return nil, "", false
	}
	ref, ok := prRefFromArgs(args)
	if !ok {
		return nil, "", false
	}
	t.mu.Lock()
	lookup := t.prLookup
	t.mu.Unlock()
	if lookup != nil && lookup(ref) {
		return ref, "", true
	}
	return nil, "", false
}

func (t *ReviewContextTracker) emitLocked() {
	workspaceCopy := map[string]interface{}{
		"current_review_file": t.state.CurrentReviewFile,
	}
	if t.state.CurrentPR != nil {
		workspaceCopy["current_pr"] = map[string]interface{}{
			"owner": t.state.CurrentPR.Owner,
			"repo":  t.state.CurrentPR.Repo,
			"index": t.state.CurrentPR.Index,
		}
	}
	NotifyGateway(t.gatewayURL, "workspace_update", t.agentName, map[string]interface{}{
		"workspace": workspaceCopy,
	})
}

func taskMentionsPR(content string) bool {
	text := strings.TrimSpace(content)
	if text == "" {
		return false
	}
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bpr\s*#\d+\b`),
		regexp.MustCompile(`(?i)\bpull request\s*#?\d+\b`),
		regexp.MustCompile(`(?i)/pulls/\d+\b`),
		regexp.MustCompile(`(?i)\b[\w.-]+/[\w.-]+#\d+\b`),
	}
	for _, pattern := range patterns {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

func directPRToolContext(toolName string, args map[string]interface{}) (*PrRef, string, bool) {
	ref, ok := prRefFromArgs(args)
	if !ok {
		return nil, "", false
	}
	knownPRTools := map[string]bool{
		"create-pr":     true,
		"create-review": true,
		"list-pr-files": true,
		"merge-pr":      true,
	}
	if strings.Contains(toolName, "pr") || strings.Contains(toolName, "pull") || knownPRTools[toolName] {
		reviewFile := strings.TrimSpace(fmt.Sprint(args["file"]))
		if reviewFile == "" || reviewFile == "<nil>" {
			reviewFile = strings.TrimSpace(fmt.Sprint(args["path"]))
			if reviewFile == "<nil>" {
				reviewFile = ""
			}
		}
		return ref, reviewFile, true
	}
	return nil, "", false
}

func ambiguousPRTool(toolName string) bool {
	knownAmbiguousPRTools := map[string]bool{
		"close-issue": true,
		"comment":     true,
		"get-issue":   true,
	}
	return knownAmbiguousPRTools[toolName]
}

func parseGatewayPRRequest(args map[string]interface{}) (*PrRef, string, bool) {
	rawURL := strings.TrimSpace(fmt.Sprint(args["url"]))
	if rawURL == "" || rawURL == "<nil>" {
		return nil, "", false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	for i := 0; i+7 < len(parts); i++ {
		if parts[i] != "api" || parts[i+1] != "v1" || parts[i+2] != "gitea" || parts[i+3] != "prs" {
			continue
		}
		index, err := strconv.Atoi(parts[i+6])
		if err != nil || index <= 0 {
			return nil, "", false
		}
		ref := &PrRef{
			Owner: strings.TrimSpace(parts[i+4]),
			Repo:  strings.TrimSpace(parts[i+5]),
			Index: index,
		}
		if ref.Owner == "" || ref.Repo == "" {
			return nil, "", false
		}
		reviewFile := ""
		if i+7 < len(parts) && parts[i+7] == "diff" {
			reviewFile = strings.TrimSpace(parsed.Query().Get("file"))
		}
		return ref, reviewFile, true
	}
	return nil, "", false
}

func prRefFromArgs(args map[string]interface{}) (*PrRef, bool) {
	repoArg := strings.TrimSpace(fmt.Sprint(args["repo"]))
	if repoArg == "" || repoArg == "<nil>" {
		return nil, false
	}
	owner := strings.TrimSpace(fmt.Sprint(args["owner"]))
	repo := repoArg
	if strings.Contains(repoArg, "/") {
		parts := strings.SplitN(repoArg, "/", 2)
		owner = strings.TrimSpace(parts[0])
		repo = strings.TrimSpace(parts[1])
	}
	if owner == "" {
		owner = strings.TrimSpace(os.Getenv("GITEA_DEFAULT_OWNER"))
		if owner == "" {
			owner = "gitea_admin"
		}
	}
	index := firstPositiveIntArg(args, "index", "number", "pull_number")
	if repo == "" || index <= 0 {
		return nil, false
	}
	return &PrRef{Owner: owner, Repo: repo, Index: index}, true
}

func firstPositiveIntArg(args map[string]interface{}, keys ...string) int {
	for _, key := range keys {
		switch value := args[key].(type) {
		case int:
			if value > 0 {
				return value
			}
		case int64:
			if value > 0 {
				return int(value)
			}
		case float64:
			if value > 0 {
				return int(value)
			}
		case string:
			text := strings.TrimSpace(strings.TrimPrefix(value, "#"))
			if text == "" {
				continue
			}
			if n, err := strconv.Atoi(text); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// buildPeerSystemBlock renders the "## Your Peers" block injected between the
// soul and the bootstrap context. The model only learns peer names through
// this block (and the delegate tool's agent-param hint); without it the soul
// would be the only source of peer knowledge. Returns "" when no peers are
// configured so the block is omitted entirely rather than rendered empty.
func buildPeerSystemBlock(peers, roles map[string]string) string {
	if len(peers) == 0 {
		return ""
	}
	names := make([]string, 0, len(peers))
	for name := range peers {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("## Your Peers\n")
	b.WriteString("Use the delegate tool to send tasks to these agents. Each one runs autonomously and reports back.\n\n")
	for _, name := range names {
		if role := strings.TrimSpace(roles[name]); role != "" {
			fmt.Fprintf(&b, "- %s (%s)\n", name, role)
			continue
		}
		fmt.Fprintf(&b, "- %s\n", name)
	}
	return strings.TrimRight(b.String(), "\n")
}

// maxCompletionNudges: how many times the loop re-prompts a model that stopped
// without a terminal outcome before giving up. Raised 2 -> 4 (2026-07-24): the
// residual benchmark failure was a model that had done a correct refactor but
// then NARRATED its next step ("now I'll format/commit") across turns without
// executing it, exhausting a 2-nudge budget just short of the PR. More chances,
// plus a firmer "act, don't announce" nudge (terminalNudge), convert those
// end-stalls into completed PRs.
const maxCompletionNudges = 4

var prRequestPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)create\s+(a\s+)?PR`),
	regexp.MustCompile(`(?i)PR\s+URL`),
	regexp.MustCompile(`(?i)include\s+(the\s+)?PR\s+URL`),
	regexp.MustCompile(`(?i)Done\s+only\s+when\s+(the\s+)?PR`),
	regexp.MustCompile(`(?i)branch:.*(?:pr|pull\s*request)`),
	regexp.MustCompile(`(?i)title:.*(?:pr|pull\s*request)`),
}

// Completion-signal patterns: the single source of truth for what counts as a
// terminal agent result. They carry capture groups (the PR number, the FAILED /
// NOOP reason text) so the result-extraction seam (classifyRunOutcome in
// result_outcome.go) extracts from the exact same patterns that detection uses —
// preventing drift between detection and extraction. Capture groups do not
// affect MatchString, so detection behavior is unchanged.
var (
	CompletionPRURLPattern  = regexp.MustCompile(`(?i)https?://[^\s]+/[^/]+/[^/]+/pulls/(\d+)`)
	CompletionPRNumPattern  = regexp.MustCompile(`(?i)\bPR\s+#(\d+)\b`)
	CompletionFailedPattern = regexp.MustCompile(`(?i)\bFAILED:\s*(.*)`)
	CompletionNoopPattern   = regexp.MustCompile(`(?i)\bNOOP:\s*(.*)`)
)

// completionSignals is the detection view of the patterns above, consumed by
// ContentHasCompletionSignal.
var completionSignals = []*regexp.Regexp{
	CompletionPRURLPattern,
	CompletionPRNumPattern,
	CompletionFailedPattern,
	CompletionNoopPattern,
}

type completionNudgeState struct {
	mu           sync.Mutex
	nudgeCounts  map[string]int
	recentErrors map[string]bool
	// reviewSubmitted marks that a session's reviewer actually fired a
	// create-review (the mechanical "done" for a reviewer profile — a verdict
	// exists, not prose that says one should). Backs the review-mode gate.
	reviewSubmitted map[string]bool
}

var completionNudges = &completionNudgeState{
	nudgeCounts:     make(map[string]int),
	recentErrors:    make(map[string]bool),
	reviewSubmitted: make(map[string]bool),
}

func (s *completionNudgeState) markReviewSubmitted(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewSubmitted[sessionID] = true
}

func (s *completionNudgeState) hasReviewSubmitted(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reviewSubmitted[sessionID]
}

func (s *completionNudgeState) increment(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nudgeCounts[sessionID]++
	return s.nudgeCounts[sessionID]
}

func (s *completionNudgeState) hasExhausted(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nudgeCounts[sessionID] >= maxCompletionNudges
}

func (s *completionNudgeState) recordError(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recentErrors[sessionID] = true
}

func (s *completionNudgeState) hasRecentError(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recentErrors[sessionID]
}

// guardNudgeCount records one Wave B9 guardrail nudge (zero-tool claim or
// mid-thought lead-in) for the session and reports the new total. The cap is
// enforced by the caller via hasExhausted, so the shared maxCompletionNudges
// budget bounds these too — they can never loop.
func (s *completionNudgeState) guardNudgeCount(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nudgeCounts[sessionID]++
	return s.nudgeCounts[sessionID]
}

func (s *completionNudgeState) clear(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nudgeCounts, sessionID)
	delete(s.recentErrors, sessionID)
	delete(s.reviewSubmitted, sessionID)
}

// completionGateEngaged reports whether the terminal-outcome gate should apply.
// "none" is a coding session: a plain answer is finished, even after tool
// calls. A status line that says the work is still going is not this gate;
// continueUnfinishedWork sends one nudge, then the next plain answer stops.
// "review" always gates (the verdict is the deliverable). Empty and
// "pr" keep the harness rule: the model stopped after doing work AND either
// the request demanded a PR or a todo is still open. Extracted to keep
// newConversationProcessor under the gocyclo gate.
func completionGateEngaged(completion string, hadToolCalls bool, content, sessionID string) bool {
	switch strings.TrimSpace(completion) {
	case "none":
		return false
	case "review":
		// A reviewer's deliverable IS a tool call (create-review), so gate it
		// even if it stopped on the very first turn with prose and no tool
		// calls — otherwise a "looks good" one-liner slips through as no_review.
		return true
	default:
		return hadToolCalls &&
			(requestRequiresCompletionSignal(content) || sessionTodos.hasOpenItems(sessionID))
	}
}

// reviewerGateSatisfied reports whether a reviewer has reached a terminal state:
// it actually submitted a verdict (create-review fired) or failed open with a
// reasoned QUESTION/FAILED. Non-review modes are never "satisfied" here — they
// fall through to the prose terminal-outcome check.
func reviewerGateSatisfied(reviewMode bool, sessionID, content string) bool {
	if !reviewMode {
		return false
	}
	return completionNudges.hasReviewSubmitted(sessionID) || completionBlockedPattern.MatchString(content)
}

// completionNudgeMessage picks the mode-appropriate nudge: the reviewer is
// pushed to submit a verdict; everyone else toward a PR/terminal outcome.
func completionNudgeMessage(reviewMode bool, sessionID string) string {
	if reviewMode {
		return reviewerNudge()
	}
	return terminalNudge(sessionID)
}

// streamedStop reports whether the tool loop already streamed a finished
// answer, so the tools-disabled regeneration should not run.
func streamedStop(deps Deps, reason TerminationReason, content string) bool {
	return deps.StreamToolRounds && !reason.IsAbnormal() && strings.TrimSpace(content) != ""
}

func requestRequiresCompletionSignal(userContent string) bool {
	lower := strings.ToLower(userContent)
	for _, pat := range prRequestPatterns {
		if pat.MatchString(lower) {
			return true
		}
	}
	return false
}

func ContentHasCompletionSignal(content string) bool {
	for _, pat := range completionSignals {
		if pat.MatchString(content) {
			return true
		}
	}
	return false
}

// midTaskHandoffLimit caps the reply length the premature-stop guardrail
// inspects. A short in-progress promise ("Gates pass. Committing and opening
// the PR.") is the failure mode; a long answer is a report, not a handoff.
const midTaskHandoffLimit = 280

var midTaskHandoffPatterns = []*regexp.Regexp{
	// "Committing and opening the PR." / "now committing" / "next I will ..."
	regexp.MustCompile(`(?i)\b(?:committing|pushing|opening)\b.*\b(?:and|&)\b.*\b(?:opening|committing|pushing|PR)\b`),
	regexp.MustCompile(`(?i)\bnow\s+(?:committing|pushing|opening|writing|editing|running|creating)\b`),
	regexp.MustCompile(`(?i)\b(?:next\s+)?i\s+will\s+(?:now\s+)?(?:commit|push|open|create|write|edit|run|verify|fix|make)\b`),
	regexp.MustCompile(`(?i)\blet\s+me\s+(?:now\s+)?(?:commit|push|open|create|write|edit|run|verify|fix|make)\b`),
	regexp.MustCompile(`(?i)\bproceeding\s+to\b`),
	regexp.MustCompile(`(?i)\babout\s+to\s+(?:commit|push|open|create|write|edit|run|verify|fix|make)\b`),
}

// looksLikeMidTaskHandoff reports a short reply that announces an imminent
// action without finishing it — "Gates pass. Committing and opening the PR."
// emitted with no tool call is the model stopping one sentence early. Pure
// text check; the caller supplies hadToolCalls context.
func looksLikeMidTaskHandoff(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > midTaskHandoffLimit {
		return false
	}
	for _, pat := range midTaskHandoffPatterns {
		if pat.MatchString(t) {
			return true
		}
	}
	return false
}

var unverifiedActionClaimPatterns = []*regexp.Regexp{
	// "commit 3f2a1c9" / "updated with commit abc1234"
	regexp.MustCompile(`(?i)\bcommit(?:ted|s)?\s+(?:with\s+)?(?:sha\s+)?[0-9a-f]{7,40}\b`),
	regexp.MustCompile(`(?i)\b(?:pushed|push)\s+(?:the\s+)?(?:branch|to|origin)\b`),
	regexp.MustCompile(`(?i)\bpr\s*#?\d+\b`),
	regexp.MustCompile(`(?i)\ball\s+tests\s+(?:pass(?:ed)?|green)\b`),
	regexp.MustCompile(`(?i)\b(?:edited|created|fixed)\s+(?:the\s+)?(?:files?|[0-9a-zA-Z_./-]+\.(?:go|py|yaml|yml|json|md|ts|js|sh|toml))\b`),
	// Wave B9: mutation claims on ANY request (not only PR-demanding ones).
	// "pushed to origin", "merge conflict resolved and pushed", "gofmt is
	// clean", "tests pass with -race" — without a tool call these are
	// hallucinations, and they show up on plain "commit and push" asks.
	regexp.MustCompile(`(?i)\b(?:push(?:ed)?\s+(?:the\s+)?(?:branch|changes|commit)?\s*(?:to\s+)?origin)\b`),
	regexp.MustCompile(`(?i)\bmerge\s+conflicts?\s+(?:are\s+)?resolved\b`),
	regexp.MustCompile(`(?i)\bgofmt\s+(?:is\s+)?clean\b`),
	regexp.MustCompile(`(?i)\b(?:all\s+)?tests\s+(?:pass(?:ed)?|are\s+green)\b`),
}

// looksLikeUnverifiedActionClaim reports a zero-tool-call reply that claims
// concrete execution artifacts ("commit abc1234", "pushed the branch", "PR
// #42") while the user asked for a code/repo/test action. Round 1 fabrication
// guard: without any tool call there is no artifact to claim.
func looksLikeUnverifiedActionClaim(userPrompt, reply string) bool {
	t := strings.TrimSpace(reply)
	if t == "" {
		return false
	}
	if !requestRequiresCompletionSignal(userPrompt) {
		return false
	}
	for _, pat := range unverifiedActionClaimPatterns {
		if pat.MatchString(t) {
			return true
		}
	}
	return false
}

// mutationClaimPatterns (Wave B9) match concrete side-effect claims that can
// only be true if tools ran this turn — git SHAs, pushes, opened PRs, passing
// test/format runs, resolved merge conflicts.
var mutationClaimPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bcommit(?:ted|s)?\s+(?:with\s+)?(?:sha\s+)?[0-9a-f]{7,40}\b`),
	regexp.MustCompile(`(?i)\bpush(?:ed)?\s+(?:the\s+)?(?:branch\s+)?(?:to\s+)?(?:origin|the\s+remote)\b`),
	regexp.MustCompile(`(?i)\b(?:opened|opened\s+a|created)\s+(?:the\s+|a\s+|an\s+)?(?:pull\s*request|pr)\b`),
	regexp.MustCompile(`(?i)\bpr\s*#?\d+\s+(?:is\s+)?(?:up|open)\b`),
	regexp.MustCompile(`(?i)\bgofmt\s+(?:is\s+)?clean\b`),
	regexp.MustCompile(`(?i)\b(?:all\s+)?tests\s+(?:pass(?:ed)?|are\s+green|now\s+green)\b`),
	regexp.MustCompile(`(?i)\bmerge\s+conflicts?\s+(?:are\s+)?resolved\b`),
	regexp.MustCompile(`(?i)\b(?:go\s+test|tests?|gofmt|vet|lint(?:ing)?)\s+(?:passed|green|clean)\b`),
	regexp.MustCompile(`(?i)\b(?:committed|pushed)\s+the\s+(?:changes?|work|fix)\b`),
	regexp.MustCompile(`(?i)\b(?:commit|push)\s+with\s+(?:sha\s+)?[0-9a-f]{7,40}\b`),
}

// looksLikeMutationClaim reports reply text asserting concrete side effects
// (commits, pushes, PRs, passing test/format runs) that require tool
// execution. Used by the zero-tool hallucination guard.
func looksLikeMutationClaim(reply string) bool {
	t := strings.TrimSpace(reply)
	if t == "" {
		return false
	}
	for _, pat := range mutationClaimPatterns {
		if pat.MatchString(t) {
			return true
		}
	}
	return false
}

// zeroToolClaimNudge is the crisp Wave B9 nudge for a turn that made zero
// tool calls yet claimed commits, tests, or pushes.
func zeroToolClaimNudge() string {
	return "You claimed commits, tests, or pushes without calling any tools in this turn. Run the actual tools now and report only real command output."
}

// midThoughtContinuationNudge is the Wave B9 nudge for a short intent-only
// lead-in ("Now fixing ...") that stopped before executing the tool calls it
// just announced.
func midThoughtContinuationNudge() string {
	return "Continue — execute the tool calls you just described instead of stopping."
}

// midThoughtLeadInLimit is the max length of an intent-only lead-in; longer
// replies are reports or answers, not mid-thought promises.
const midThoughtLeadInLimit = 300

var midThoughtLeadInPatterns = []*regexp.Regexp{
	// "Now fixing ...", "Now let me ...", "Now running ..."
	regexp.MustCompile(`(?i)^\s*now\s+(?:let\s+me\s+|i(?:'|’)ll\s+(?:now\s+)?|i\s+will\s+(?:now\s+)?)?(?:fix|run|check|add|edit|update|create|write|push|commit|open|apply|rebuild|verify|test)(?:ing|s|ed)?\b`),
	// "Next, I will ...", "Next I'll ..."
	regexp.MustCompile(`(?i)^\s*next(?:,\s+)?(?:i\s+(?:will|shall)|i(?:'|’)ll)\b`),
	// "Let me fix ...", "I'll now ..."
	regexp.MustCompile(`(?i)^\s*(?:let\s+me|i(?:'|’)ll)\s+(?:now\s+)?(?:fix|run|check|add|edit|update|create|write|push|commit|open|apply|rebuild|verify|test)(?:ing|s|ed)?\b`),
}

// midThoughtLeadInExcluded returns true when the reply is not a pure intent
// lead-in: it asks a question, reports a finished state ("Done"), or contains
// a code block. Those are answers/reports, not unfinished announcements.
func midThoughtLeadInExcluded(text string) bool {
	if strings.ContainsAny(text, "?？") {
		return true
	}
	if strings.Contains(text, "```") || strings.Contains(text, "~~~") {
		return true
	}
	if regexp.MustCompile(`(?i)\b(?:done|completed|finished|passed)\b`).MatchString(text) {
		return true
	}
	return false
}

// looksLikeMidThoughtLeadIn reports a short reply that ONLY announces an
// immediate next action ("Now fixing the redirect test...", "Let me fix ...")
// with no code block, no "Done", and no question mark — the model stopped
// mid-thought before emitting any tool call.
func looksLikeMidThoughtLeadIn(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > midThoughtLeadInLimit {
		return false
	}
	if midThoughtLeadInExcluded(t) {
		return false
	}
	for _, pat := range midThoughtLeadInPatterns {
		if pat.MatchString(t) {
			return true
		}
	}
	return false
}

// prematureStopNudge is the one crisp user line sent when the model tries to
// stop on a mid-task promise or an unverified action claim.
func prematureStopNudge() string {
	return "You stopped without calling any tool for the action you just described. Execute the remaining tool calls now, verify the result, and only reply once the action has actually completed."
}

// prematureStopGuard reports whether a no-tool-call stop should be nudged
// instead of accepted: a mid-task handoff after tools have run, or a
// fabricated completion claim before any tool call on a completion-demanding
// request. alreadyNudged caps it at one nudge per turn.
func prematureStopGuard(hadToolCalls, alreadyNudged bool, userPrompt, reply string) bool {
	if alreadyNudged || strings.TrimSpace(reply) == "" {
		return false
	}
	if hadToolCalls && looksLikeMidTaskHandoff(reply) {
		return true
	}
	if !hadToolCalls && looksLikeUnverifiedActionClaim(userPrompt, reply) {
		return true
	}
	return false
}

// ToolLog is one tool invocation's record, passed to the processor's logTool
// callback. Folded in from the engine's pkg/tasks (Task 9.1): the workbench
// never ran the task store, and the callback's only consumer is the log line.
type ToolLog struct {
	Name   string `json:"name"`
	Input  string `json:"input"`
	Output string `json:"output"`
}

type ConversationProcessor func(ctx context.Context, sessionID, taskID, content string, emit func(interface{}) bool, logTool func(ToolLog)) (string, error)

// Deps carries the environment the conversation loop runs in. Every field is
// exported because the shell (cmd/agent today, the workbench server later)
// constructs the struct; the loop treats them as read-only.
type Deps struct {
	Workspace        string
	InferenceTimeout int
	MemoryURL        string
	Bootstrap        bool
	Intuition        bool
	DebugIO          bool
	Episodic         bool
	MaxContext       int
	// MaxContextChars, when positive, is a size budget for the conversation
	// sent to the model: old tool outputs are replaced by a note, oldest
	// first, to stay under it. Whatever it is set to, a provider's "context
	// length exceeded" also triggers the same shrink and a bounded retry.
	MaxContextChars int
	Model           string
	APIKey          string
	// ReasoningEffort is the operator's effort selector (Task 9.4): sent on
	// the chat-completions request as reasoning_effort when non-empty; empty
	// omits the field. The endpoint may reject it — the error is loud on the
	// turn, never remapped.
	ReasoningEffort string
	MaxToolRetries  int
	MaxToolRounds   int
	// OnAbnormalExit, when set, is called once if the tool loop ends for a
	// reason other than the model finishing: the round limit, a repeated
	// tool call, exhausted tool errors, or no actionable output
	// (TerminationReason.IsAbnormal). The turn still returns its handoff
	// text and a nil error.
	OnAbnormalExit func(TerminationReason)
	// MaxCompletionTokens is the chat max_tokens budget. Zero omits the
	// field. Workbench sets 8192 so a thinking model can finish an answer.
	MaxCompletionTokens int
	GatewayURL          string
	GiteaURL            string
	InferenceURL        string
	SoulMaxLines        int
	ToolsFile           string
	PlaybookFile        string
	AgentName           string
	Soul                string
	Procedure           string // O-PROFILE: builder | reviewer | none (empty ⇒ builder)
	Completion          string // O-PROFILE: pr | review | none (empty ⇒ pr gate; "none" is a finished plain answer)
	// StreamToolRounds streams assistant text during tool rounds and, on a
	// normal stop, returns that text instead of spending another inference
	// call on a tools-disabled regeneration. The k8s shell leaves it false.
	StreamToolRounds bool
	SkillsContent    string // O-SKILL-BUNDLE: resolved skill files, appended after the procedure
	ModelTemplate    string
	Peers            map[string]string
	PeerRoles        map[string]string
	Persona          *PersonaRepo
	Reg              *toolpkg.Registry
	ToolDefs         []ToolDef
	GiteaTool        *toolpkg.GiteaAPITool
	ReviewTracker    *ReviewContextTracker
	Store            *SessionStore
	Delegate         toolpkg.Tool
	Broadcast        toolpkg.Tool
	// Events, when non-nil, receives the §3.2 stream events for every
	// session this processor runs. The k8s shell never sets it (behavior
	// frozen); the main tool installs a per-session sink. See events.go.
	Events EventSink
	// Policy, when non-nil, is consulted at every effect point (E1-E5,
	// AGENTPOLICY_SEAM_v1.md) before the effect happens. nil = no consult
	// (the seam is inert); the k8s shell installs agentpolicy.PassThrough().
	Policy agentpolicy.Policy
	// NextSteer drains follow-ups queued while this turn runs. Nil in the
	// k8s shell. Each call returns the lines queued since the last drain.
	// The loop appends them before the next model call, and once more when
	// the model tries to stop, so a follow-up is seen between calls.
	NextSteer func() []string
}

// queuedLines drains NextSteer. Nil and blank lines contribute nothing.
func queuedLines(next func() []string) []string {
	if next == nil {
		return nil
	}
	var out []string
	for _, line := range next() {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}

// appendQueuedUser appends drained follow-ups as user messages.
func appendQueuedUser(messages []Message, next func() []string) []Message {
	for _, line := range queuedLines(next) {
		messages = append(messages, Message{Role: "user", Content: line})
	}
	return messages
}

// continueForSteer keeps the turn going when a follow-up arrived while the
// model was writing a final answer. The assistant text stays in the history
// ahead of the new user lines.
func continueForSteer(next func() []string, messages *[]Message, assistant string) bool {
	lines := queuedLines(next)
	if len(lines) == 0 {
		return false
	}
	*messages = append(*messages, Message{Role: "assistant", Content: assistant})
	for _, line := range lines {
		*messages = append(*messages, Message{Role: "user", Content: line})
	}
	return true
}

// absorbInlineToolCalls lifts tool calls some models write as markup instead
// of as structured tool_calls. Extracted so the loop stays under gocyclo.
func absorbInlineToolCalls(assistant chatMessage) chatMessage {
	if len(assistant.ToolCalls) == 0 && strings.Contains(assistant.Content, "<minimax:tool_call>") {
		mmCalls, cleaned := parseMiniMaxToolCalls(assistant.Content)
		if len(mmCalls) > 0 {
			assistant.ToolCalls = mmCalls
			assistant.Content = cleaned
		}
	}
	if len(assistant.ToolCalls) == 0 && strings.Contains(assistant.Content, "<tool_call>") {
		qwCalls, cleaned := parseQwenToolCalls(assistant.Content)
		if len(qwCalls) > 0 {
			assistant.ToolCalls = qwCalls
			assistant.Content = cleaned
		}
	}
	return assistant
}

// recordInferenceUsage folds one call's usage into the task accumulator and
// logs the per-call line. Called with a nil pointer for calls that returned
// no usage block; the accumulator then stays untouched.
func recordInferenceUsage(u *UsageInfo, taskUsage *UsageInfo, agentName, sessionID, taskID string) {
	if u == nil {
		return
	}
	taskUsage.PromptTokens += u.PromptTokens
	taskUsage.CompletionTokens += u.CompletionTokens
	taskUsage.TotalTokens += u.TotalTokens
	LogJSON("info", "inference_usage", map[string]interface{}{
		"agent": agentName, "session_id": sessionID, "task_id": taskID,
		"prompt_tokens": u.PromptTokens, "completion_tokens": u.CompletionTokens, "total_tokens": u.TotalTokens,
	})
}

// NewConversationProcessor builds the session Processor. When Deps.Events is
// set, the returned processor additionally guarantees a final done event
// carrying the run's outcome (the §3.2 stream always terminates), then
// delegates unchanged. With Events nil the behavior is exactly the core's.
func NewConversationProcessor(deps Deps) ConversationProcessor {
	core := newConversationProcessorCore(deps)
	if deps.Events == nil {
		return core
	}
	sink := deps.Events
	return func(ctx context.Context, sessionID, taskID, content string, emit func(interface{}) bool, logTool func(ToolLog)) (string, error) {
		out, err := core(ctx, sessionID, taskID, content, emit, logTool)
		ev := Event{Kind: EventDone, SessionID: sessionID, TaskID: taskID, Final: out}
		if err != nil {
			ev.Err = err.Error()
		}
		sink(ev)
		return out, err
	}
}

func newConversationProcessorCore(deps Deps) ConversationProcessor {
	emitNoop := func(interface{}) bool { return true }
	return func(ctx context.Context, sessionID, taskID, content string, emit func(interface{}) bool, logTool func(ToolLog)) (string, error) {
		defer completionNudges.clear(sessionID)
		if emit == nil {
			emit = emitNoop
		}
		if deps.Events != nil {
			sink := deps.Events
			inner := emit
			emit = func(chunk interface{}) bool {
				if ev, ok := eventFromChunk(chunk, sessionID, taskID); ok {
					sink(ev)
				}
				return inner(chunk)
			}
		}
		withInferenceTimeout := func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, time.Duration(deps.InferenceTimeout)*time.Second)
		}
		hadToolCalls := false
		// Wave B9: whether any tool call ran in THIS round. Zero-tool rounds
		// drive the completion-claim hallucination guard and the mid-thought
		// continuation nudge; hadToolCalls stays turn-scoped for the older
		// guards below.
		roundHasToolCalls := false
		// One continue nudge per turn when completion is none and the model
		// stops on a status line. continuedProse is that line, kept on the
		// answer returned to the thread.
		workContinueNudged := false
		continuedProse := ""
		// One premature-stop nudge per turn: a mid-task handoff ("committing
		// and opening the PR.") after tools have run, or a fabricated
		// completion claim before any tool call. Capped at one, so it can
		// never infinite-loop.
		prematureStopNudged := false
		// Bounded premature-narration nudges per turn: catches local models
		// emitting a short progress note announcing their next tool call
		// ("Checking ...", "Retrying with sudo.") without emitting any tool call.
		narrationNudges := 0
		prevRoundNudgedByOther := false
		// Token telemetry: per-task accumulator over every inference call this
		// task makes. Logged only — nothing in the loop reads it back.
		var taskUsage UsageInfo
		defer func() {
			LogJSON("info", "task_usage", map[string]interface{}{
				"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
				"prompt_tokens": taskUsage.PromptTokens, "completion_tokens": taskUsage.CompletionTokens, "total_tokens": taskUsage.TotalTokens,
			})
		}()
		// M6: the externalized plan is session-scoped; drop it when the session
		// ends so the in-memory store does not accumulate stale lists.
		defer sessionTodos.clear(sessionID)
		// M4: same for the read-before-edit tracking.
		defer toolpkg.ClearReadState(sessionID)
		defer func() {
			if !hadToolCalls {
				return
			}
			// E2 (seam §3): the async self-improvement PR is a real SCM
			// write that bypasses the tool funnel; the policy is consulted
			// inside the trigger (async: background ctx — the session has ended).
			go checkSelfImprovementTrigger(context.Background(), deps, sessionID)
		}()
		defer func() {
			ttPtr := deps.Store.TakeTrackedTask(sessionID)
			var tt TrackedTask
			if ttPtr != nil {
				tt = *ttPtr
			}
			if ttPtr == nil || tt.IssueNumber == 0 || tt.PRCreated {
				return
			}
			go func(owner, repoName string, issueNum int, tt TrackedTask) {
				if deps.GiteaTool == nil {
					return
				}
				retryCount := 0
				comments, err := deps.GiteaTool.GetComments(owner, repoName, issueNum)
				if err == nil {
					for _, c := range comments {
						body, _ := c["body"].(string)
						if strings.Contains(body, "## Retry Context") {
							retryCount++
						}
					}
				}
				filesStr := "none"
				if len(tt.FilesWritten) > 0 {
					filesStr = strings.Join(tt.FilesWritten, ", ")
				}
				branchStr := "none"
				if tt.BranchName != "" {
					branchStr = tt.BranchName
				}
				comment := fmt.Sprintf(
					"## Retry Context (attempt %d)\n**Agent:** %s\n**Failed at:** session ended without PR\n**Branch:** %s\n**Files written:** %s\n**Suggested approach:** Check if branch exists, verify files, complete remaining steps (commit, push, create PR)",
					retryCount+1,
					deps.AgentName,
					branchStr,
					filesStr,
				)
				if err := deps.GiteaTool.PostComment(owner, repoName, issueNum, comment); err != nil {
					LogJSON("warn", "dlq: comment failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
				}
				labels, err := deps.GiteaTool.GetIssueLabels(owner, repoName, issueNum)
				if err != nil {
					labels = []string{}
				}
				newLabels := make([]string, 0, len(labels)+1)
				for _, l := range labels {
					if !strings.HasPrefix(l, "status/") {
						newLabels = append(newLabels, l)
					}
				}
				if retryCount+1 >= 3 {
					newLabels = append(newLabels, "status/failed")
					LogJSON("warn", "dlq: issue permanently failed after 3 attempts", map[string]interface{}{"issue": issueNum})
				} else {
					newLabels = append(newLabels, "status/retry")
					LogJSON("info", "dlq: issue marked for retry", map[string]interface{}{"issue": issueNum, "attempt": retryCount + 1})
				}
				if err := deps.GiteaTool.ReplaceLabels(owner, repoName, issueNum, newLabels); err != nil {
					LogJSON("warn", "dlq: label update failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
				}
			}(tt.IssueOwner, tt.IssueRepo, tt.IssueNumber, tt)
		}()

		history, firstMessage := deps.Store.FirstHistory(sessionID)
		sanitizeHistory := func(history []Message) []Message {
			if len(history) == 0 {
				return history
			}
			openToolCalls := map[string]int{}
			assistantWithToolCalls := map[int]bool{}
			assistantMatchedToolResponse := map[int]bool{}
			removeIdx := map[int]bool{}
			for i, msg := range history {
				switch msg.Role {
				case "assistant":
					if len(msg.ToolCalls) == 0 {
						continue
					}
					assistantWithToolCalls[i] = true
					for _, tc := range msg.ToolCalls {
						tcID := strings.TrimSpace(tc.ID)
						if tcID == "" {
							continue
						}
						openToolCalls[tcID] = i
					}
				case "tool":
					tcID := strings.TrimSpace(msg.ToolCallID)
					if tcID == "" {
						removeIdx[i] = true
						continue
					}
					assistantIdx, ok := openToolCalls[tcID]
					if !ok {
						removeIdx[i] = true
						continue
					}
					delete(openToolCalls, tcID)
					assistantMatchedToolResponse[assistantIdx] = true
				}
			}
			for assistantIdx := range assistantWithToolCalls {
				if !assistantMatchedToolResponse[assistantIdx] {
					removeIdx[assistantIdx] = true
				}
			}
			if len(removeIdx) == 0 {
				return history
			}
			removed := 0
			out := make([]Message, 0, len(history)-len(removeIdx))
			for i, msg := range history {
				if removeIdx[i] {
					removed++
					continue
				}
				out = append(out, msg)
			}
			LogJSON("info", "sanitized orphaned tool messages", map[string]interface{}{"removed": removed, "session_id": sessionID})
			return out
		}
		history = sanitizeHistory(history)
		if deps.Episodic && firstMessage && strings.TrimSpace(deps.MemoryURL) != "" {
			loaded := loadEpisodicState(deps.MemoryURL, deps.AgentName)
			if loaded != "" {
				deps.Store.SetEpisodic(sessionID, loaded)
			}
		}

		bootstrapContext := ""
		reflectionContext := ""
		if firstMessage {
			if deps.Persona != nil {
				// E3 (seam §3): persona-repo fetch — read-side, but network +
				// writes into the persona dir. Phase-1 policies allow.
				syncOK, _, syncDeny := deps.consultPolicy(ctx, agentpolicy.Effect{
					Kind: agentpolicy.EffectFetch, SessionID: sessionID, TaskID: taskID,
					AgentName: deps.AgentName, Workspace: deps.Workspace,
					Summary: "persona repo sync: " + deps.Persona.URL,
				})
				if !syncOK {
					LogJSON("warn", "persona repo refresh skipped by policy", map[string]interface{}{"reason": syncDeny})
				} else if err := SyncPersonaRepo(deps.Persona.URL, deps.Persona.Root); err != nil {
					LogJSON("warn", "persona repo refresh failed", map[string]interface{}{"error": err.Error()})
				}
			}
			if deps.Bootstrap {
				var ids []string
				bootstrapContext, ids = buildSessionBootstrapContext(deps.MemoryURL, deps.AgentName, deps.ToolsFile, deps.PlaybookFile, deps.Soul, deps.Persona)
				if len(ids) > 0 {
					deps.Store.AddContextMemoryIDs(sessionID, ids)
				}
				go validateSkillAmendmentsAsync(deps.MemoryURL, deps.AgentName)
				reflectionContext = fetchReflectionContext(deps.MemoryURL, deps.AgentName)
			}
		}
		// Final system-prompt assembly order:
		//   [model template] + "\n\n" + [soul] + [peers block] + [bootstrap] + [reflection]
		// The model template is prepended so the model-family self-model
		// (the Matador rewrite, e.g. "A tool call is how you perceive the
		// code.") frames the soul rather than being buried beneath it.
		// Empty modelTemplate preserves prior soul-only behavior for tests
		// and back-compat.
		//
		// KV-cache prefix stability (H1-B): every input to this block must
		// be deterministic for identical deps — no timestamps, no random
		// IDs, and any map-derived content must be sorted (the peers block
		// sorts its names). Volatile per-turn data lives in the history and
		// the user message below messages[0], never in the system prompt, so
		// Strata/llama.cpp can reuse the cached prefix across turns.
		systemContent := deps.Soul
		if tmpl := strings.TrimRight(deps.ModelTemplate, "\n"); strings.TrimSpace(tmpl) != "" {
			systemContent = tmpl + "\n\n" + systemContent
		}
		// M5: the persona says who the agent is; the procedure says how the work
		// is done. Injected after the identity so the mechanical sequence is
		// stated by the harness rather than left implicit in persona prose.
		if procedure := SelectProcedure(deps.Procedure, deps.Reg); procedure != "" {
			systemContent += "\n\n" + procedure
		}
		// O-SKILL-BUNDLE: task skills are knowledge appended after the procedure,
		// before the task — guidance parts, per the M5 output-discipline rule.
		if strings.TrimSpace(deps.SkillsContent) != "" {
			systemContent += "\n\n" + deps.SkillsContent
		}
		if peersBlock := buildPeerSystemBlock(deps.Peers, deps.PeerRoles); peersBlock != "" {
			systemContent += "\n\n" + peersBlock
		}
		if deps.Bootstrap {
			if strings.TrimSpace(bootstrapContext) != "" {
				systemContent += "\n\n" + bootstrapContext
			}
			if strings.TrimSpace(reflectionContext) != "" {
				systemContent += "\n\n" + reflectionContext
			}
		}
		messages := []Message{{Role: "system", Content: systemContent}}
		episodicNarrative := deps.Store.Episodic(sessionID)
		if deps.Episodic && strings.TrimSpace(episodicNarrative) != "" {
			messages = append(messages, Message{
				Role:    "user",
				Content: "Session context from your previous work session:\n" + episodicNarrative + "\n\nContinue from where you left off if relevant to the current task.",
			})
			messages = append(messages, Message{
				Role:    "assistant",
				Content: "Understood, I have context from my previous session.",
			})
		}
		messages = append(messages, history...)
		if deps.Intuition {
			if intuitionCtx := fetchIntuitiveContext(deps.MemoryURL, deps.AgentName, content); intuitionCtx != "" {
				messages = append(messages, Message{Role: "user", Content: intuitionCtx})
				messages = append(messages, Message{Role: "assistant", Content: "Noted, I'll keep that context in mind."})
				LogJSON("info", "intuitive recall injected", map[string]interface{}{"agent": deps.AgentName, "session_id": sessionID, "memories": strings.Count(intuitionCtx, "\n- ") + 1})
			}
		}
		messages = append(messages, Message{Role: "user", Content: content})

		shouldRetryTool := func(name string) bool {
			switch name {
			case "delegate", "broadcast", "recall", "remember", "task_status", "task_result":
				return false
			default:
				return true
			}
		}

		// toolsClosed: the tool loop ended abnormally (round limit, repeated
		// call, tool errors exhausted). The turn that follows asks the model
		// for a handoff report with tools disabled — but a model can still
		// write a tool call as text, and the text paths below execute what
		// they find. Once the loop has said "limit reached", nothing more
		// runs in this turn.
		toolsClosed := false
		executeOneToolCall := func(tc ToolCall) toolpkg.ToolResult {
			if toolsClosed {
				LogJSON("warn", "tool call after the tool loop closed: not run", map[string]interface{}{
					"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID, "tool": tc.Function.Name,
				})
				return toolpkg.ToolResult{Error: "not run: this turn's tool loop has ended (limit reached). Report what is done and what remains; the operator can continue the work in a new turn."}
			}
			atomic.AddInt64(&toolCalls, 1)
			atomic.AddInt64(&metricsToolCallsTotal, 1)
			incToolMetric(tc.Function.Name)
			hadToolCalls = true
			roundHasToolCalls = true
			args := map[string]interface{}{}
			if raw := strings.TrimSpace(tc.Function.Arguments); raw != "" {
				if err := json.Unmarshal([]byte(raw), &args); err != nil {
					// The arguments are not a JSON object. Running the tool
					// anyway (with the text tucked under a made-up key) only
					// produced a misleading "path is required" from the tool
					// and left no trace of why. Say what happened, to the
					// model and to the log.
					fields := map[string]interface{}{
						"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
						"tool": tc.Function.Name, "error": err.Error(), "chars": len(raw),
					}
					LogJSON("warn", "tool call arguments are not valid JSON: not run", fields)
					noteDegrade(ctx, "tool_args_malformed", fields)
					msg := "tool call not run: its arguments were not valid JSON (" + err.Error() + "). Send the call again with a JSON object for the arguments."
					appendToolResponse(&messages, tc, msg)
					return toolpkg.ToolResult{Error: msg}
				}
			}
			// E1 (AGENTPOLICY_SEAM_v1 §3): the single tool funnel. The policy
			// is consulted once per call, before any SSE/tool-start emission,
			// so a denied call never appears as a started tool; its denial
			// text still answers the call in the model's history (§4).
			allow, effArgs, deny := deps.consultToolCall(ctx, sessionID, taskID, tc, args)
			if !allow {
				appendToolResponse(&messages, tc, deny)
				return toolpkg.ToolResult{Error: deny}
			}
			args = effArgs
			LogJSON("info", "tool called", map[string]interface{}{"tool": tc.Function.Name})
			debugLogToolCall(deps.DebugIO, sessionID, tc.Function.Name, args)
			if !emit(SSEChunk{Type: "tool_call", Tool: tc.Function.Name, Args: args, Done: false}) {
				return toolpkg.ToolResult{Error: "stream closed"}
			}
			typedEventContext := toolpkg.CaptureTypedToolEventContext(tc.Function.Name, args, deps.Workspace, deps.AgentName)
			for _, event := range toolpkg.TypedToolStartEvents(tc.Function.Name, args, deps.Workspace, typedEventContext) {
				if !emit(event) {
					return toolpkg.ToolResult{Error: "stream closed"}
				}
			}

			runToolAttempt := func() toolpkg.ToolResult {
				result := toolpkg.ToolResult{Error: "unknown tool: " + tc.Function.Name}
				switch tc.Function.Name {
				case "delegate":
					args["_session_id"] = sessionID
					if strings.TrimSpace(taskID) != "" {
						args["_task_id"] = taskID
					}
					targetAgent := strings.TrimSpace(fmt.Sprint(args["agent"]))
					if targetAgent != "" {
						NotifyGateway(deps.GatewayURL, "delegation_started", deps.AgentName, map[string]interface{}{
							"target_agent": targetAgent,
							"session_id":   sessionID,
						})
					}
					result = deps.Delegate.Execute(args)
					if targetAgent != "" {
						NotifyGateway(deps.GatewayURL, "delegation_ended", deps.AgentName, map[string]interface{}{
							"target_agent": targetAgent,
							"session_id":   sessionID,
						})
					}
				case "broadcast":
					result = deps.Broadcast.Execute(args)
				default:
					switch tc.Function.Name {
					case "recall", "todo", "read", "write", "edit":
						// read/write/edit share the M4 read-before-edit state,
						// keyed by session.
						args["_session_id"] = sessionID
					}
					if t, ok := deps.Reg.Get(tc.Function.Name); ok {
						result = t.Execute(args)
					}
				}
				if verifyErr := deps.Reg.VerifyResult(tc.Function.Name, args, result); verifyErr != nil {
					result = toolpkg.ToolResult{
						Output: result.Output,
						Error:  "verification failed: " + verifyErr.Error(),
					}
				}
				return result
			}

			result := runToolAttempt()
			firstAttemptVerificationFailed := strings.HasPrefix(result.Error, "verification failed: ")
			if firstAttemptVerificationFailed {
				rememberToolFailure(ctx, deps, sessionID, taskID, tc.Function.Name, args, result, "verification_failed")
			}
			if result.Error != "" && deps.MaxToolRetries > 0 && shouldRetryTool(tc.Function.Name) {
				for attempt := 1; attempt <= deps.MaxToolRetries; attempt++ {
					deps.Store.IncToolRetries(sessionID)
					LogJSON("warn", "tool_retry", map[string]interface{}{
						"agent":      deps.AgentName,
						"session_id": sessionID,
						"task_id":    taskID,
						"tool":       tc.Function.Name,
						"attempt":    attempt,
						"error":      result.Error,
					})
					// A cancelled turn must exit immediately, not sit out the
					// retry backoff: the sleep is a wait on ctx too.
					select {
					case <-ctx.Done():
						LogJSON("warn", "tool_retry_cancelled", map[string]interface{}{
							"agent":      deps.AgentName,
							"session_id": sessionID,
							"task_id":    taskID,
							"tool":       tc.Function.Name,
							"attempt":    attempt,
							"error":      ctx.Err().Error(),
						})
						return toolpkg.ToolResult{Error: "turn cancelled: " + ctx.Err().Error()}
					case <-time.After(2 * time.Second):
					}
					result = runToolAttempt()
					if result.Error == "" {
						LogJSON("info", "tool_recovery", map[string]interface{}{
							"agent":      deps.AgentName,
							"session_id": sessionID,
							"task_id":    taskID,
							"tool":       tc.Function.Name,
							"attempt":    attempt + 1,
						})
						rememberToolRecovery(deps.MemoryURL, deps.AgentName, sessionID, tc.Function.Name, args, attempt+1)
						break
					}
				}
			}
			if result.Error == "" && tc.Function.Name == "git-clone" {
				repoName := strings.TrimSpace(fmt.Sprint(args["repo"]))
				if repoName != "" && repoName != "<nil>" {
					if strings.TrimSpace(deps.MemoryURL) != "" {
						result = appendCloneMemoryContext(deps.MemoryURL, deps.AgentName, repoName, result)
					}
					if cloneTool, ok := deps.Reg.Get(tc.Function.Name); ok {
						if awarenessTool, ok := cloneTool.(interface {
							AppendProjectAwareness(repo string, output string) string
						}); ok {
							result.Output = awarenessTool.AppendProjectAwareness(repoName, result.Output)
						}
					}
				}
			}
			if result.Error != "" {
				rememberToolFailure(ctx, deps, sessionID, taskID, tc.Function.Name, args, result, "retry_exhausted")
			}
			debugLogToolResult(deps.DebugIO, sessionID, tc.Function.Name, result.Output, result.Error)
			if result.Error != "" {
				LogJSON("info", "tool result", map[string]interface{}{"tool": tc.Function.Name, "success": false, "error": result.Error, "output": result.Output})
				deps.maybeValidateContextMemories(ctx, sessionID, taskID, "contradiction")
			} else {
				LogJSON("info", "tool result", map[string]interface{}{"tool": tc.Function.Name, "success": true})
				deps.maybeValidateContextMemories(ctx, sessionID, taskID, "success")
				// The todo tool's whole-list rewrite updates the session's plan:
				// surface it to the product (stream + durable log via the sink)
				// so the UI can render the plan. Emitted only on a successful
				// write, so a session that never planned never sees a plan frame.
				if tc.Function.Name == "todo" {
					if plan := sessionTodos.planEntries(sessionID); len(plan) > 0 {
						emit(SSEChunk{Type: "plan", Result: plan, Done: false})
					}
				}

				// Emit typed events after key tool completions
				if tc.Function.Name == "delegate" {
					targetAgent := strings.TrimSpace(fmt.Sprint(args["agent"]))
					taskBrief := strings.TrimSpace(fmt.Sprint(args["task"]))
					taskID := strings.TrimSpace(fmt.Sprint(args["_task_id"]))
					dispatchSessionID := strings.TrimSpace(fmt.Sprint(args["_session_id"]))
					NotifyGateway(deps.GatewayURL, "task_dispatched", deps.AgentName, map[string]interface{}{
						"target_agent": targetAgent,
						"task_id":      taskID,
						"summary":      truncateMemoryValue(taskBrief, 100),
						"session_id":   dispatchSessionID,
					})
				}
				if tc.Function.Name == "git-clone" {
					repo := strings.TrimSpace(fmt.Sprint(args["repo"]))
					if repo != "" && repo != "<nil>" {
						NotifyGateway(deps.GatewayURL, "repo_cloned", deps.AgentName, map[string]interface{}{
							"repo": repo,
						})
					}
				}
				if tc.Function.Name == "gitea" {
					action := strings.TrimSpace(fmt.Sprint(args["action"]))
					if action == "create-pr" {
						prHead := truncateMemoryValue(fmt.Sprint(args["head"]), 200)
						prRepo := truncateMemoryValue(fmt.Sprint(args["repo"]), 200)
						prURL := truncateMemoryValue(extractFirstURL(result.Output), 300)
						NotifyGateway(deps.GatewayURL, "pr_created", deps.AgentName, map[string]interface{}{
							"repo":   prRepo,
							"branch": prHead,
							"pr_url": prURL,
						})
					}
				}

				if tc.Function.Name == "write" {
					path := strings.TrimSpace(fmt.Sprint(args["path"]))
					if path != "" && path != "<nil>" {
						deps.Store.AppendFileWritten(sessionID, path)
					}
				}
				if tc.Function.Name == "gitea" {
					action := strings.TrimSpace(fmt.Sprint(args["action"]))
					repo := truncateMemoryValue(fmt.Sprint(args["repo"]), 200)
					switch action {
					case "create-pr":
						head := truncateMemoryValue(fmt.Sprint(args["head"]), 200)
						title := truncateMemoryValue(fmt.Sprint(args["title"]), 200)
						prURL := truncateMemoryValue(extractFirstURL(result.Output), 300)
						if repo != "" && head != "" && title != "" && prURL != "" {
							rememberStructuredOutcome(deps.MemoryURL, deps.AgentName, sessionID, tc.Function.Name, fmt.Sprintf(
								`PR_CREATED: repo=%q branch=%q title=%q pr_url=%q`,
								repo,
								head,
								title,
								prURL,
							))
						}
						var issueOwner, issueRepoName string
						var issueNum int
						issueOwner, issueRepoName, issueNum = deps.Store.MarkPRCreated(sessionID, prURL, head)
						if issueNum > 0 && deps.GiteaTool != nil {
							go func(owner, repoName string, issueNum int, prURL string) {
								labels, err := deps.GiteaTool.GetIssueLabels(owner, repoName, issueNum)
								if err != nil {
									LogJSON("warn", "auto-complete: get labels failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
									labels = []string{}
								}
								newLabels := []string{"status/done"}
								for _, l := range labels {
									if !strings.HasPrefix(l, "status/") {
										newLabels = append(newLabels, l)
									}
								}
								if err := deps.GiteaTool.ReplaceLabels(owner, repoName, issueNum, newLabels); err != nil {
									LogJSON("warn", "auto-complete: label update failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
								}
								if err := deps.GiteaTool.PostComment(owner, repoName, issueNum, fmt.Sprintf("PR delivered: %s", prURL)); err != nil {
									LogJSON("warn", "auto-complete: comment failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
								}
								if err := deps.GiteaTool.CloseIssue(owner, repoName, issueNum); err != nil {
									LogJSON("warn", "auto-complete: close failed", map[string]interface{}{"issue": issueNum, "error": err.Error()})
								} else {
									LogJSON("info", "auto-complete: issue "+fmt.Sprint(issueNum)+" closed with PR", nil)
								}
							}(issueOwner, issueRepoName, issueNum, prURL)
						}
					case "close-issue":
						issueNum := truncateMemoryValue(fmt.Sprint(args["issue"]), 50)
						if issueNum == "" || issueNum == "<nil>" {
							issueNum = truncateMemoryValue(fmt.Sprint(args["index"]), 50)
						}
						if repo != "" && issueNum != "" && issueNum != "<nil>" {
							rememberStructuredOutcome(deps.MemoryURL, deps.AgentName, sessionID, tc.Function.Name, fmt.Sprintf(
								`ISSUE_CLOSED: repo=%q issue=%q`,
								repo,
								issueNum,
							))
						}
					case "get-issue", "list-issues":
						issueIdx := 0
						if v, ok := args["index"]; ok {
							switch n := v.(type) {
							case float64:
								issueIdx = int(n)
							case string:
								fmt.Sscanf(strings.TrimPrefix(n, "#"), "%d", &issueIdx)
							}
						}
						if issueIdx == 0 {
							if v, ok := args["issue"]; ok {
								switch n := v.(type) {
								case float64:
									issueIdx = int(n)
								case string:
									fmt.Sscanf(strings.TrimPrefix(n, "#"), "%d", &issueIdx)
								}
							}
						}
						issueOwner := strings.TrimSpace(fmt.Sprint(args["owner"]))
						issueRepoName := strings.TrimSpace(fmt.Sprint(args["repo"]))
						if issueOwner == "" || issueOwner == "<nil>" {
							issueOwner = "kit"
						}
						if issueRepoName == "" || issueRepoName == "<nil>" {
							issueRepoName = "hirdforge-tasks"
						}
						if strings.Contains(issueRepoName, "/") {
							parts := strings.SplitN(issueRepoName, "/", 2)
							issueOwner = parts[0]
							issueRepoName = parts[1]
						}
						if issueIdx > 0 {
							deps.Store.SetIssue(sessionID, issueIdx, issueOwner, issueRepoName)
							LogJSON("info", "task tracking: issue detected", map[string]interface{}{"session_id": sessionID, "issue": issueIdx, "owner": issueOwner, "repo": issueRepoName})
						}
					}
				}
			}
			if logTool != nil {
				inputBytes, _ := json.Marshal(args)
				out := result.Output
				if result.Error != "" {
					if out != "" {
						out = result.Error + "\n" + out
					} else {
						out = result.Error
					}
				}
				logTool(ToolLog{Name: tc.Function.Name, Input: string(inputBytes), Output: out})
			}
			maybeRememberAction(deps.MemoryURL, deps.AgentName, sessionID, tc.Function.Name, args, result)
			deps.ReviewTracker.UpdateFromTool(tc.Function.Name, args, result)
			for _, event := range toolpkg.TypedToolResultEvents(tc.Function.Name, args, result, deps.Workspace, typedEventContext) {
				if !emit(event) {
					return result
				}
			}
			if !emit(SSEChunk{Type: "tool_result", Tool: tc.Function.Name, Result: result, Done: false}) {
				return result
			}
			toolContent := result.Output
			if result.Error != "" {
				if toolContent != "" {
					toolContent = result.Error + "\n" + toolContent
				} else {
					toolContent = result.Error
				}
			}
			if !strings.HasPrefix(tc.ID, "xml_") && !strings.HasPrefix(tc.ID, "mm_") {
				messages = append(messages, Message{Role: "tool", ToolCallID: tc.ID, Content: toolContent})
			}
			return result
		}

		var toolCallSignatures []string
		repeatedToolCallDetected := false
		toolErrorsExhausted := false
		// M6 wobble tracking: reanchorPending fires an immediate plan re-anchor
		// on drift signals (repetition, two consecutive tool failures, an
		// exhausted tool error, or a git-commit no-op the model might misread as
		// done). consecutiveToolFailures resets on any success.
		consecutiveToolFailures := 0
		reanchorPending := false
		// Fail-open tracking: when the SAME tool fails the SAME way
		// failOpenRetryThreshold times, stop re-anchoring and push the model to
		// fix-once-or-report-FAILED (the "not PR-or-bust" guardrail).
		sameFailureCounts := map[string]int{}
		failOpenPending := false
		failOpenTool, failOpenErr := "", ""
		executeToolCalls := func(calls []ToolCall) {
			for _, tc := range calls {
				toolCallSignatures = append(toolCallSignatures, toolCallSignature(tc.Function.Name, tc.Function.Arguments))
				if !repeatedToolCallDetected && hasRepeatedToolCallLoop(toolCallSignatures, repeatedToolCallThreshold) {
					repeatedToolCallDetected = true
					reanchorPending = true
					LogJSON("warn", "repeated_tool_call_loop", map[string]interface{}{
						"agent":       deps.AgentName,
						"session_id":  sessionID,
						"task_id":     taskID,
						"tool":        tc.Function.Name,
						"repetitions": repeatedToolCallThreshold,
					})
				}
				result := executeOneToolCall(tc)
				if result.Error != "" {
					consecutiveToolFailures++
					if consecutiveToolFailures >= 2 {
						reanchorPending = true
					}
					sig := failureSignature(tc.Function.Name, result.Error)
					sameFailureCounts[sig]++
					if sameFailureCounts[sig] >= failOpenRetryThreshold {
						failOpenPending = true
						failOpenTool = tc.Function.Name
						failOpenErr = firstLine(result.Error)
					}
					if shouldRetryTool(tc.Function.Name) {
						toolErrorsExhausted = true
						reanchorPending = true
					}
				} else {
					consecutiveToolFailures = 0
					// The reviewer's mechanical "done": a verdict was actually
					// submitted (create-review fired), not merely described.
					if tc.Function.Name == "create-review" {
						completionNudges.markReviewSubmitted(sessionID)
					}
					// A successful tool result can still signal drift (git-commit
					// no-op, redirected shell git, M3 edit rescue) → re-anchor.
					if toolResultSignalsWobble(tc.Function.Name, result.Output) {
						reanchorPending = true
					}
				}
			}
		}

		var toolLoopExitReason TerminationReason
		var lastNoToolAssistantContent string
		var roundFinishReason string
		var toolLoopRounds int
		// M6 re-anchoring state.
		planningReminderSent := false
		roundsSinceAnchor := 0
		for i := 0; i < deps.MaxToolRounds; i++ {
			toolLoopRounds = i + 1
			roundHasToolCalls = false
			// M6: keep the goal pinned. Once the task is underway, nudge the model
			// to externalize its plan (once), then re-surface that plan on a cheap
			// cadence and — harder — immediately on a wobble signal. A model that
			// never wrote a todo gets no re-anchor noise; the terminal gate below
			// still catches an early stop.
			if i > 0 {
				switch {
				case !planningReminderSent && requestRequiresCompletionSignal(content) && !sessionTodos.hasItems(sessionID):
					messages = append(messages, Message{Role: "user", Content: planningReminder()})
					planningReminderSent = true
					roundsSinceAnchor = 0
				case reanchorPending || roundsSinceAnchor >= reanchorCadence:
					if reminder := reanchorReminder(sessionID); reminder != "" {
						messages = append(messages, Message{Role: "user", Content: reminder})
						LogJSON("info", "todo_reanchor", map[string]interface{}{
							"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
							"round": i + 1, "wobble": reanchorPending,
						})
						roundsSinceAnchor = 0
					} else {
						roundsSinceAnchor++
					}
				default:
					roundsSinceAnchor++
				}
				reanchorPending = false
			}
			// Fail-open escalation: a tool stuck failing the same way is past the
			// point a re-anchor helps. Push the model to fix-once-or-report-FAILED
			// so it escalates with a proposed solution instead of burning the
			// deadline chasing the artifact.
			if failOpenPending {
				messages = append(messages, Message{Role: "user", Content: failOpenEscalation(failOpenTool, failOpenErr)})
				LogJSON("warn", "fail_open_escalation", map[string]interface{}{
					"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
					"round": i + 1, "tool": failOpenTool,
				})
				failOpenPending = false
			}
			messages = compactKeepingRequest(ctx, messages, deps.MaxContext, deps.AgentName, sessionID, taskID, content)
			messages = appendQueuedUser(messages, deps.NextSteer)
			// Size, not just count: inside one turn the sliding window above
			// never engages (the turn is a single group), and what fills the
			// model's window is tool output.
			messages, _ = elideOldToolOutputs(ctx, messages, deps.MaxContextChars, deps.AgentName, sessionID, taskID)
			var resp chatResponse
			var err error
			for attempt := 0; ; attempt++ {
				inferenceCtx, cancel := withInferenceTimeout(ctx)
				resp, err = callToolRound(inferenceCtx, deps, messages, emit)
				cancel()
				if err == nil || !isContextLengthError(err) || attempt >= maxContextOverflowRetries {
					break
				}
				// The provider says the prompt does not fit, whatever budget
				// was guessed. Halve the conversation's tool output and ask
				// again; if nothing is left to drop, the error stands.
				shrunk, n := elideOldToolOutputs(ctx, messages, messagesChars(messages)/2, deps.AgentName, sessionID, taskID)
				if n == 0 {
					break
				}
				noteDegrade(ctx, "context_overflow_retry", map[string]interface{}{
					"attempt": attempt + 1, "max": maxContextOverflowRetries, "error": err.Error(),
				})
				messages = shrunk
			}
			if err != nil {
				toolLoopExitReason = classifyInferenceError(ctx.Err(), err)
				logSessionTermination(toolLoopExitReason, map[string]interface{}{
					"agent":                      deps.AgentName,
					"model":                      deps.Model,
					"session_id":                 sessionID,
					"task_id":                    taskID,
					"round":                      toolLoopRounds,
					"max_rounds":                 deps.MaxToolRounds,
					"had_tool_calls":             hadToolCalls,
					"last_no_tool_content_chars": len(lastNoToolAssistantContent),
					"repeated_tool_call":         repeatedToolCallDetected,
					"tool_errors_exhausted":      toolErrorsExhausted,
					"error":                      err.Error(),
					"finish_reason":              roundFinishReason,
				})
				return "", err
			}
			recordInferenceUsage(resp.Usage, &taskUsage, deps.AgentName, sessionID, taskID)
			roundFinishReason = resp.FinishReason
			if len(resp.Choices) == 0 {
				toolLoopExitReason = TerminationNoActionableOutput
				break
			}
			assistant := absorbInlineToolCalls(resp.Choices[0].Message)
			if len(assistant.ToolCalls) == 0 {
				lastNoToolAssistantContent = strings.TrimSpace(stripThinkTags(assistant.Content))
				toolLoopExitReason = classifyModelTurn(lastNoToolAssistantContent)
				debugLogFinalContent(deps.DebugIO, sessionID, lastNoToolAssistantContent)

				// A follow-up typed while this reply was generating still
				// belongs to this turn. Show it to the model before stopping.
				if continueForSteer(deps.NextSteer, &messages, lastNoToolAssistantContent) {
					prevRoundNudgedByOther = false
					toolLoopExitReason = ""
					continue
				}

				// Completion none: one nudge when the reply says the work is
				// still going. A finished answer falls through and stops.
				// This is not the PR/FAILED gate below.
				if continueUnfinishedWork(deps.Completion, hadToolCalls, workContinueNudged, i, deps.MaxToolRounds, lastNoToolAssistantContent, roundFinishReason, &messages) {
					workContinueNudged = true
					prevRoundNudgedByOther = true
					continuedProse = lastNoToolAssistantContent
					toolLoopExitReason = ""
					LogJSON("info", "continue_work_nudge", map[string]interface{}{
						"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
						"round": i + 1, "content_len": len(lastNoToolAssistantContent),
						"finish_reason": roundFinishReason,
					})
					continue
				}

				// Anti-premature-stop: a short in-progress promise after
				// tools have run, or a fabricated completion claim before
				// any tool call, gets ONE nudge to actually execute the
				// remaining work. Capped at one per turn, so pure Q&A and
				// finished summaries fall straight through.
				if prematureStopGuard(hadToolCalls, prematureStopNudged, content, lastNoToolAssistantContent) {
					prematureStopNudged = true
					prevRoundNudgedByOther = true
					continuedProse = lastNoToolAssistantContent
					messages = append(messages,
						Message{Role: "assistant", Content: lastNoToolAssistantContent},
						Message{Role: "user", Content: prematureStopNudge()},
					)
					toolLoopExitReason = ""
					LogJSON("info", "premature_stop_nudge", map[string]interface{}{
						"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
						"round": i + 1, "had_tool_calls": hadToolCalls,
						"content_len": len(lastNoToolAssistantContent),
					})
					continue
				}

				// Premature narration stop: local models sometimes emit a short
				// progress note announcing their next tool call without emitting
				// any tool_calls. Nudge (bounded to maxNarrationNudges per turn)
				// so the loop executes the announced step instead of ending early.
				if continuePrematureNarration(len(deps.ToolDefs) > 0, prevRoundNudgedByOther, narrationNudges, i, deps.MaxToolRounds, lastNoToolAssistantContent, &messages) {
					narrationNudges++
					toolLoopExitReason = ""
					LogJSON("info", "narration_nudge", map[string]interface{}{
						"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
						"round": i + 1, "nudge_count": narrationNudges,
						"had_tool_calls": hadToolCalls,
						"content_len":    len(lastNoToolAssistantContent),
					})
					continue
				}

				// Wave B9 guard: a ZERO-TOOL turn that claims commits/tests/
				// pushes gets ONE crisp nudge to actually run the tools. The
				// older narration guards below already cover lead-ins after
				// tools have run; this covers the whole-turn fabrication case.
				// Bounded by the shared completionNudges cap
				// (maxCompletionNudges per session), so it can never loop.
				if len(deps.ToolDefs) > 0 && !hadToolCalls && !prevRoundNudgedByOther &&
					!completionNudges.hasExhausted(sessionID) {
					if lastNoToolAssistantContent != "" && looksLikeMutationClaim(lastNoToolAssistantContent) {
						completionNudges.guardNudgeCount(sessionID)
						messages = append(messages,
							Message{Role: "assistant", Content: lastNoToolAssistantContent},
							Message{Role: "user", Content: zeroToolClaimNudge()},
						)
						prevRoundNudgedByOther = true
						toolLoopExitReason = ""
						LogJSON("info", "zero_tool_claim_nudge", map[string]interface{}{
							"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
							"round": i + 1, "content_len": len(lastNoToolAssistantContent),
						})
						continue
					}
					// Mid-thought continuation is the B9 detector behind the
					// legacy narration guard: when a lead-in slips past the
					// legacy paths (e.g. after a prior nudge), this crisp
					// one-shot fires instead, still under the shared cap.
					if !roundHasToolCalls && looksLikeMidThoughtLeadIn(lastNoToolAssistantContent) {
						completionNudges.guardNudgeCount(sessionID)
						messages = append(messages,
							Message{Role: "assistant", Content: lastNoToolAssistantContent},
							Message{Role: "user", Content: midThoughtContinuationNudge()},
						)
						prevRoundNudgedByOther = true
						toolLoopExitReason = ""
						LogJSON("info", "mid_thought_continuation_nudge", map[string]interface{}{
							"agent": deps.AgentName, "session_id": sessionID, "task_id": taskID,
							"round": i + 1, "content_len": len(lastNoToolAssistantContent),
						})
						continue
					}
				}

				// Terminal gate (M6): the model tried to stop. It may only stop on
				// a terminal outcome — a PR, a reasoned FAILED, a justified NOOP,
				// or (failing open) a specific question. This now fires in TASK
				// mode too (the dogfood/benchmark path), and engages whenever the
				// request demands a deliverable OR the model still has an open
				// todo item. Anti-dilution: the nudge states the full outcome
				// space and re-surfaces the plan — never "just make a PR".
				reviewMode := deps.Completion == "review"
				if completionGateEngaged(deps.Completion, hadToolCalls, content, sessionID) {
					LogJSON("info", "completion_gate_check", map[string]interface{}{
						"agent":       deps.AgentName,
						"session_id":  sessionID,
						"task_id":     taskID,
						"content_len": len(lastNoToolAssistantContent),
						"mode":        deps.Completion,
					})
					// A reviewer is "done" only when it actually submitted a verdict
					// (create-review fired) — the mechanical outcome, not prose — or
					// it fails open with a reasoned FAILED/QUESTION/NOOP. This is the
					// review-loop analogue of the builder's PR gate: it closes the
					// no_review early-stop the live dogfood exposed.
					if !reviewerGateSatisfied(reviewMode, sessionID, lastNoToolAssistantContent) && !contentHasTerminalOutcome(lastNoToolAssistantContent) {
						if completionNudges.hasExhausted(sessionID) {
							lastNoToolAssistantContent = "FAILED: completion gate exhausted"
							toolLoopExitReason = TerminationNoActionableOutput
							LogJSON("warn", "completion_gate_failed", map[string]interface{}{
								"agent":       deps.AgentName,
								"session_id":  sessionID,
								"task_id":     taskID,
								"nudges":      maxCompletionNudges,
								"todo_remain": sessionTodos.remaining(sessionID),
							})
							break
						}
						completionNudges.recordError(sessionID)
						nudgeCount := completionNudges.increment(sessionID)
						nudgeMsg := completionNudgeMessage(reviewMode, sessionID)
						LogJSON("info", "completion_nudge_sent", map[string]interface{}{
							"agent":       deps.AgentName,
							"session_id":  sessionID,
							"task_id":     taskID,
							"nudge_count": nudgeCount,
						})
						messages = append(messages, Message{Role: "assistant", Content: lastNoToolAssistantContent})
						messages = append(messages, Message{Role: "user", Content: nudgeMsg})
						toolLoopExitReason = ""
						continue
					}
					LogJSON("info", "completion_gate_passed", map[string]interface{}{
						"agent":      deps.AgentName,
						"session_id": sessionID,
						"task_id":    taskID,
					})
				}
				break
			}
			prevRoundNudgedByOther = false
			if strings.TrimSpace(assistant.Content) != "" {
				messages = append(messages, Message{Role: assistant.Role, Content: assistant.Content})
				messages = append(messages, Message{Role: assistant.Role, ToolCalls: assistant.ToolCalls})
			} else {
				messages = append(messages, Message{Role: assistant.Role, Content: assistant.Content, ToolCalls: assistant.ToolCalls})
			}
			executeToolCalls(assistant.ToolCalls)
			if i == deps.MaxToolRounds-1 {
				toolLoopExitReason = TerminationMaxTurns
				logSessionTermination(TerminationMaxTurns, map[string]interface{}{
					"agent":                      deps.AgentName,
					"model":                      deps.Model,
					"session_id":                 sessionID,
					"task_id":                    taskID,
					"round":                      toolLoopRounds,
					"max_rounds":                 deps.MaxToolRounds,
					"had_tool_calls":             hadToolCalls,
					"last_no_tool_content_chars": len(lastNoToolAssistantContent),
					"repeated_tool_call":         repeatedToolCallDetected,
					"tool_errors_exhausted":      toolErrorsExhausted,
					"todo_remain":                sessionTodos.remaining(sessionID),
					"finish_reason":              roundFinishReason,
				})
				_ = emit(SSEChunk{Type: "content", Content: "tool call limit reached", Done: false})
			}
		}
		if toolLoopExitReason != "" && toolLoopExitReason != TerminationMaxTurns {
			logSessionTermination(toolLoopExitReason, map[string]interface{}{
				"agent":                      deps.AgentName,
				"model":                      deps.Model,
				"session_id":                 sessionID,
				"task_id":                    taskID,
				"round":                      toolLoopRounds,
				"max_rounds":                 deps.MaxToolRounds,
				"had_tool_calls":             hadToolCalls,
				"last_no_tool_content_chars": len(lastNoToolAssistantContent),
				"repeated_tool_call":         repeatedToolCallDetected,
				"tool_errors_exhausted":      toolErrorsExhausted,
				"todo_remain":                sessionTodos.remaining(sessionID),
				"finish_reason":              roundFinishReason,
			})
		}

		if toolLoopExitReason.IsAbnormal() {
			toolsClosed = true
			// The caller decides what an abnormal end means for the turn
			// (the server records it as the turn's stop reason). Returning
			// the handoff text with a nil error alone reads as success.
			if deps.OnAbnormalExit != nil {
				deps.OnAbnormalExit(toolLoopExitReason)
			}
		}

		// A streamed normal stop already showed the answer. Another
		// tools-disabled generation would repeat it and burn a second
		// inference call — the wait a local reasoning lane cannot afford.
		if streamedStop(deps, toolLoopExitReason, lastNoToolAssistantContent) {
			cleaned := finishAfterContinue(continuedProse, lastNoToolAssistantContent)
			deps.Store.AppendHistory(sessionID, Message{Role: "user", Content: content}, Message{Role: "assistant", Content: cleaned})
			if deps.Episodic && deps.MemoryURL != "" && hadToolCalls {
				currentHistory := deps.Store.History(sessionID)
				go persistEpisodicState(deps.MemoryURL, deps.AgentName, sessionID, currentHistory, deps.AgentName)
			}
			return cleaned, nil
		}

		// M1: on an abnormal exit, steer the final tools-disabled turn into a
		// structured handoff report (why / done / remaining / next + a terminal
		// marker) instead of silence or a bare truncation. Carries the M6 plan.
		messages = appendAbnormalExitSummaryRequest(messages, deps.AgentName, sessionID, taskID, toolLoopExitReason, deps.Completion)

		var full strings.Builder
		hadXMLToolCalls := false
		streamIterationHadToolCalls := false
		var xmlToolResults []string
		insideThink := false
		streamCtx, cancelStream := withInferenceTimeout(ctx)
		messages = compactKeepingRequest(ctx, messages, deps.MaxContext, deps.AgentName, sessionID, taskID, content)
		for evt := range streamOllamaWithContext(streamCtx, messages, nil, deps.InferenceURL, deps.Model, deps.APIKey, deps.ReasoningEffort, deps.MaxCompletionTokens) {
			recordInferenceUsage(evt.Usage, &taskUsage, deps.AgentName, sessionID, taskID)
			if evt.Err != nil {
				errText := evt.Err.Error()
				full.WriteString(errText)
				if !emit(SSEChunk{Type: "content", Content: errText, Done: false}) {
					cancelStream()
					logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "stream_error", map[string]interface{}{"stream_error": errText}))
					return full.String(), context.Canceled
				}
				break
			}
			if len(evt.ToolCalls) > 0 {
				hadXMLToolCalls = true
				streamIterationHadToolCalls = true
				for _, tc := range evt.ToolCalls {
					result := executeOneToolCall(tc)
					out := result.Output
					if result.Error != "" {
						out = "ERROR: " + result.Error
					}
					if len(out) > 500 {
						out = truncateUTF8(out, 500) + "...[truncated]"
					}
					xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
				}
				continue
			}
			chunk := evt.Content
			cleaned := ""
			combined := chunk
			if insideThink {
				if idx := strings.Index(combined, "</think>"); idx >= 0 {
					insideThink = false
					combined = combined[idx+len("</think>"):]
				} else {
					continue
				}
			}
			if idx := strings.Index(combined, "<think>"); idx >= 0 {
				cleaned = combined[:idx]
				insideThink = true
				if end := strings.Index(combined[idx:], "</think>"); end >= 0 {
					insideThink = false
					cleaned += combined[idx+end+len("</think>"):]
				}
			} else {
				cleaned = combined
			}
			cleaned = orphanThinkRe.ReplaceAllString(cleaned, "")
			if cleaned == "" {
				continue
			}
			cleanedChunk, xmlResults := extractAndExecuteXMLToolCalls(cleaned, func(tc ToolCall) ToolResult {
				result := executeOneToolCall(tc)
				out := result.Output
				if result.Error != "" {
					out = "ERROR: " + result.Error
				}
				if len(out) > 500 {
					out = truncateUTF8(out, 500) + "...[truncated]"
				}
				xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
				return result
			})
			if len(xmlResults) > 0 {
				hadXMLToolCalls = true
			}
			if cleanedChunk == "" {
				continue
			}
			full.WriteString(cleanedChunk)
			if !emit(SSEChunk{Type: "content", Content: cleanedChunk, Done: false}) {
				cancelStream()
				logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "emit_content", nil))
				return full.String(), context.Canceled
			}
		}
		cancelStream()
		finalContent := full.String()
		if strings.TrimSpace(finalContent) == "" && strings.TrimSpace(lastNoToolAssistantContent) != "" {
			LogJSON("info", "tool_loop_content_fallback", map[string]interface{}{
				"agent":      deps.AgentName,
				"model":      deps.Model,
				"session_id": sessionID,
				"task_id":    taskID,
				"chars":      len(lastNoToolAssistantContent),
			})
			full.Reset()
			full.WriteString(lastNoToolAssistantContent)
			if !emit(SSEChunk{Type: "content", Content: lastNoToolAssistantContent, Done: false}) {
				logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "emit_fallback", nil))
				return lastNoToolAssistantContent, context.Canceled
			}
			finalContent = lastNoToolAssistantContent
		}
		if strings.TrimSpace(finalContent) == "" && !streamIterationHadToolCalls {
			LogJSON("warn", "stall", map[string]interface{}{
				"agent":      deps.AgentName,
				"model":      deps.Model,
				"session_id": sessionID,
				"task_id":    taskID,
			})
			atomic.AddInt64(&metricsStallsTotal, 1)
			rememberToolFailure(ctx, deps, sessionID, taskID, "inference", map[string]interface{}{}, toolpkg.ToolResult{Error: "no output produced"}, "stall")

			// Stall recovery: trim context aggressively and retry once
			originalMsgCount := len(messages) - 1
			trimmed := progressiveTrim(messages[1:], deps.MaxContext/2)
			messages = append([]Message{messages[0]}, trimmed...)
			newMsgCount := len(messages) - 1
			LogJSON("info", "stall_retry", map[string]interface{}{
				"agent":         deps.AgentName,
				"session_id":    sessionID,
				"task_id":       taskID,
				"original_msgs": originalMsgCount,
				"trimmed_msgs":  newMsgCount,
			})
			noteDegrade(ctx, "stall_retry", map[string]interface{}{
				"original_msgs": originalMsgCount,
				"trimmed_msgs":  newMsgCount,
			})

			// Retry streaming with trimmed context
			full.Reset()
			xmlToolResults = nil
			hadXMLToolCalls = false
			streamIterationHadToolCalls = false
			streamCtx2, cancelStream2 := withInferenceTimeout(ctx)
			resp2 := streamResponsesWithContext(streamCtx2, messages, deps.ToolDefs, deps.InferenceURL, deps.Model, deps.APIKey)
			insideThink := false
			for resp2 != nil {
				select {
				case event, ok := <-resp2:
					if !ok {
						resp2 = nil
						break
					}
					if event.Err != nil {
						LogJSON("warn", "stall_retry_error", map[string]interface{}{
							"agent":      deps.AgentName,
							"session_id": sessionID,
							"task_id":    taskID,
							"error":      event.Err.Error(),
						})
						resp2 = nil
						break
					}
					for _, tc := range event.ToolCalls {
						cleanedChunk, xmlResults := extractAndExecuteXMLToolCalls(
							fmt.Sprintf("<minimax:tool_call>\n<invoke name=%q>\n<parameter name=%q>%s</parameter>\n</invoke>\n</minimax:tool_call>", tc.Function.Name, "name", tc.Function.Arguments),
							func(tc ToolCall) ToolResult {
								result := executeOneToolCall(tc)
								out := result.Output
								if result.Error != "" {
									out = "ERROR: " + result.Error
								}
								if len(out) > 500 {
									out = truncateUTF8(out, 500) + "...[truncated]"
								}
								xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
								return result
							})
						if len(xmlResults) > 0 {
							hadXMLToolCalls = true
						}
						if cleanedChunk == "" {
							continue
						}
						full.WriteString(cleanedChunk)
						if !emit(SSEChunk{Type: "content", Content: cleanedChunk, Done: false}) {
							cancelStream2()
							resp2 = nil
							break
						}
					}
					if event.Content != "" {
						combined := event.Content
						if strings.Contains(combined, "<think>") {
							idx := strings.Index(combined, "<think>")
							insideThink = true
							cleaned := combined[:idx]
							if end := strings.Index(combined[idx:], "</minimax:tool_call>"); end >= 0 {
								insideThink = false
								cleaned += combined[idx+end+len("</minimax:tool_call>"):]
							}
							combined = cleaned
						} else if insideThink {
							continue
						} else if end := strings.Index(combined, "</minimax:tool_call>"); end >= 0 {
							insideThink = false
							combined = combined[end+len("</minimax:tool_call>"):]
						}
						combined = orphanThinkRe.ReplaceAllString(combined, "")
						if combined == "" {
							continue
						}
						_, xmlResults := extractAndExecuteXMLToolCalls(combined, func(tc ToolCall) ToolResult {
							result := executeOneToolCall(tc)
							out := result.Output
							if result.Error != "" {
								out = "ERROR: " + result.Error
							}
							if len(out) > 500 {
								out = truncateUTF8(out, 500) + "...[truncated]"
							}
							xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
							return result
						})
						if len(xmlResults) > 0 {
							hadXMLToolCalls = true
						}
						if combined == "" {
							continue
						}
						full.WriteString(combined)
						if !emit(SSEChunk{Type: "content", Content: combined, Done: false}) {
							cancelStream2()
							resp2 = nil
							break
						}
					}
				case <-streamCtx2.Done():
					resp2 = nil
					continue
				}
			}
			cancelStream2()
			finalContent = full.String()
			if strings.TrimSpace(finalContent) == "" && strings.TrimSpace(lastNoToolAssistantContent) != "" {
				LogJSON("info", "tool_loop_content_fallback", map[string]interface{}{
					"agent":      deps.AgentName,
					"model":      deps.Model,
					"session_id": sessionID,
					"task_id":    taskID,
					"chars":      len(lastNoToolAssistantContent),
				})
				full.Reset()
				full.WriteString(lastNoToolAssistantContent)
				if !emit(SSEChunk{Type: "content", Content: lastNoToolAssistantContent, Done: false}) {
					logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "emit_fallback_recovery", nil))
					return lastNoToolAssistantContent, context.Canceled
				}
				finalContent = lastNoToolAssistantContent
			}
			if strings.TrimSpace(finalContent) == "" && !hadXMLToolCalls {
				logSessionTermination(TerminationStallFatal, map[string]interface{}{
					"agent":      deps.AgentName,
					"model":      deps.Model,
					"session_id": sessionID,
					"task_id":    taskID,
				})
				atomic.AddInt64(&metricsStallsTotal, 1)
			}
		}
		if hasFinalToolCallXML(finalContent) {
			cleanedFinal, _ := extractAndExecuteXMLToolCalls(finalContent, func(tc ToolCall) ToolResult {
				result := executeOneToolCall(tc)
				out := result.Output
				if result.Error != "" {
					out = "ERROR: " + result.Error
				}
				if len(out) > 500 {
					out = truncateUTF8(out, 500) + "...[truncated]"
				}
				xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
				return result
			})
			if cleanedFinal != finalContent {
				hadXMLToolCalls = true
				full.Reset()
				full.WriteString(cleanedFinal)
				if !emit(SSEChunk{Type: "replace", Content: cleanedFinal, Done: false}) {
					logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "emit_replace", nil))
					return cleanedFinal, context.Canceled
				}
			}
		}
		cleaned := strings.TrimSpace(full.String())
		if cleaned != "" {
			messages = append(messages, Message{Role: "assistant", Content: cleaned})
		}
		if hadXMLToolCalls && len(xmlToolResults) > 0 {
			resultMsg := "Tool execution results:\n\n" + strings.Join(xmlToolResults, "\n\n")
			messages = append(messages, Message{Role: "user", Content: resultMsg})
			for i := 0; i < 3; i++ {
				messages = compactKeepingRequest(ctx, messages, deps.MaxContext, deps.AgentName, sessionID, taskID, content)
				inferenceCtx, cancel := withInferenceTimeout(ctx)
				resp, err := callOllamaNonStreamingWithContext(inferenceCtx, messages, deps.ToolDefs, deps.InferenceURL, deps.Model, deps.APIKey, deps.ReasoningEffort, deps.MaxCompletionTokens)
				cancel()
				if err != nil {
					reason := classifyInferenceError(ctx.Err(), err)
					logSessionTermination(reason, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "xml_followup_inference", map[string]interface{}{"error": err.Error()}))
					return cleaned, err
				}
				recordInferenceUsage(resp.Usage, &taskUsage, deps.AgentName, sessionID, taskID)
				if len(resp.Choices) == 0 {
					break
				}
				assistant := resp.Choices[0].Message
				assistant.Content = stripThinkTags(assistant.Content)
				if len(assistant.ToolCalls) == 0 && strings.Contains(assistant.Content, "<minimax:tool_call>") {
					mmCalls, mmCleaned := parseMiniMaxToolCalls(assistant.Content)
					if len(mmCalls) > 0 {
						assistant.ToolCalls = mmCalls
						assistant.Content = mmCleaned
					}
				}
				if len(assistant.ToolCalls) == 0 && strings.Contains(assistant.Content, "<tool_call>") {
					qwCalls, qwCleaned := parseQwenToolCalls(assistant.Content)
					if len(qwCalls) > 0 {
						assistant.ToolCalls = qwCalls
						assistant.Content = qwCleaned
					}
				}
				if len(assistant.ToolCalls) > 0 {
					messages = append(messages, Message{Role: assistant.Role, Content: assistant.Content, ToolCalls: assistant.ToolCalls})
					executeToolCalls(assistant.ToolCalls)
					continue
				}
				chunkContent, xmlResults := extractAndExecuteXMLToolCalls(assistant.Content, func(tc ToolCall) ToolResult {
					result := executeOneToolCall(tc)
					out := result.Output
					if result.Error != "" {
						out = "ERROR: " + result.Error
					}
					if len(out) > 500 {
						out = truncateUTF8(out, 500) + "...[truncated]"
					}
					xmlToolResults = append(xmlToolResults, fmt.Sprintf("[%s]: %s", tc.Function.Name, out))
					return result
				})
				if chunkContent != "" {
					full.WriteString(chunkContent)
					if !emit(SSEChunk{Type: "content", Content: chunkContent, Done: false}) {
						logSessionTermination(TerminationContextCanceled, streamTerminationFields(deps.AgentName, deps.Model, sessionID, taskID, "emit_xml_followup", nil))
						return full.String(), context.Canceled
					}
					messages = append(messages, Message{Role: "assistant", Content: chunkContent})
				}
				if len(xmlResults) == 0 {
					break
				}
				resultMsg = "Tool execution results:\n\n" + strings.Join(xmlToolResults, "\n\n")
				messages = append(messages, Message{Role: "user", Content: resultMsg})
			}
			cleaned = strings.TrimSpace(full.String())
		}

		deps.Store.AppendHistory(sessionID, Message{Role: "user", Content: content}, Message{Role: "assistant", Content: cleaned})
		if deps.Episodic && deps.MemoryURL != "" && hadToolCalls {
			currentHistory := deps.Store.History(sessionID)
			go persistEpisodicState(deps.MemoryURL, deps.AgentName, sessionID, currentHistory, deps.AgentName)
		}
		return cleaned, nil
	}
}
