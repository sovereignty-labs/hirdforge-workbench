package agent

import (
	"regexp"
	"strings"
)

// maxNarrationNudges bounds how many times a single turn can nudge a model that
// stops after narrating its next action without emitting a tool call.
const maxNarrationNudges = 2

// narrationMaxLen caps the reply length inspected by the premature-narration
// detector. Real progress notes ("Checking the journal...", "Retrying with
// sudo.") are short; long responses are reports or summaries, not mid-action
// narration stops.
const narrationMaxLen = 600

// narrationNudge is the user-role continuation message appended when the model
// narrates an unexecuted next step without calling a tool.
func narrationNudge() string {
	return "You announced a next step without calling a tool. Execute that step now with a tool call, or if you are completely done, provide your final summary without announcing further checks."
}

const narrationGerundVerb = `(?:` +
	`re-?testing|re-?checking|re-?running|re-?verifying|re-?trying|re-?reading|re-?fetching|re-?probing|re-?querying|` +
	`checking|retrying|testing|trying|verifying|running|inspecting|reading|fetching|querying|probing|polling|tailing|` +
	`scanning|listing|searching|grepping|pulling|pushing|committing|opening|editing|writing|updating|fixing|measuring|` +
	`collecting|gathering|confirming|comparing|executing|invoking|calling|starting|restarting|loading|pinging|curling|` +
	`looking(?:\s+(?:at|into|up|for))?|` +
	`switching\s+to|moving\s+(?:on\s+)?to|proceeding\s+(?:to|with)|continuing\s+(?:to|with)` +
	`)`

const narrationBaseVerb = `(?:` +
	`re-?test|re-?check|re-?run|re-?verify|re-?try|re-?read|re-?fetch|re-?probe|re-?query|` +
	`check|retry|test|try|verify|run|inspect|read|fetch|query|probe|poll|tail|` +
	`scan|list|search|grep|pull|push|commit|open|edit|write|update|fix|measure|` +
	`collect|gather|confirm|compare|execute|invoke|call|start|restart|load|ping|curl|` +
	`look(?:\s+(?:at|into|up|for))?|` +
	`switch\s+to|move\s+(?:on\s+)?to|proceed(?:\s+(?:to|with))?|continue(?:\s+(?:to|with))?` +
	`)`

var (
	narrationSentenceSplitRe = regexp.MustCompile(`(?:[.!?]+\s+|\r?\n+)`)
	narrationClauseSplitRe   = regexp.MustCompile(`(?:\s*—\s*|\s+–\s+|\s+--\s+|;\s+)`)

	narrationHeadingRe = regexp.MustCompile(`^#{1,6}\s+\S`)

	narrationExclusionPatterns = []*regexp.Regexp{
		// Operator gates, approval requests, and explicit handoffs to the user.
		regexp.MustCompile(`(?i)\bgate\s+for\s+you\b`),
		regexp.MustCompile(`(?i)\bneed\s+your\s+(?:explicit\s+)?(?:yes|approval|confirmation|ok|go-ahead|sign-off|permission|input)\b`),
		regexp.MustCompile(`(?i)\bawaiting\s+(?:your\s+)?(?:approval|confirmation|go-ahead|decision|input|reply)\b`),
		regexp.MustCompile(`(?i)\bwaiting\s+(?:for|on)\s+your\s+(?:approval|confirmation|yes|ok|go-ahead|decision|input|reply)\b`),
		regexp.MustCompile(`(?i)\bplease\s+(?:confirm|approve|advise|let\s+me\s+know)\b`),
		regexp.MustCompile(`(?i)\blet\s+me\s+know\b`),
		regexp.MustCompile(`(?i)\bi(?:'ll|\s+will)\s+leave\b`),
		regexp.MustCompile(`(?i)\b(?:should\s+i|shall\s+i|want\s+me\s+to|would\s+you\s+like\s+me\s+to|do\s+you\s+want\s+me\s+to)\b`),
		// Explicit completion / report markers.
		regexp.MustCompile(`(?i)\bround\s+(?:complete|completed|report|done|summary)\b`),
		regexp.MustCompile(`(?i)\ball\s+checks?\s+(?:done|complete|completed|passed|passing|green)\b`),
		regexp.MustCompile(`(?i)\b(?:final\s+)?summary\s*:`),
		regexp.MustCompile(`(?i)\btask\s+(?:complete|completed|done)\b`),
	}

	// Trailing-clause positive signals.
	narrationLeadingGerundRe = regexp.MustCompile(`(?i)^(?:(?:now|next|first|also|then)[,:\s]+)?` + narrationGerundVerb + `\b`)
	narrationOneFinalCheckRe = regexp.MustCompile(`(?i)^(?:doing\s+|running\s+)?one\s+(?:final|last|more|quick)\s+(?:\w+\s+){0,3}(?:check|probe|test|verification|curl|ping|query|look)\b`)
	narrationIntentPatterns  = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:let\s+me|i'll|i\s+will|i'm\s+going\s+to|i\s+am\s+going\s+to|going\s+to|about\s+to|now\s+i'll|now\s+i\s+will)\s+(?:now\s+|just\s+|quickly\s+|go\s+ahead\s+and\s+)?` + narrationBaseVerb + `\b`),
		regexp.MustCompile(`(?i)\b(?:i'm|i\s+am|now\s+i'm|now\s+i\s+am)\s+(?:now\s+|just\s+)?` + narrationGerundVerb + `\b`),
		regexp.MustCompile(`(?i)\b(?:i'll|i\s+will|let\s+me|going\s+to)\b[^.!?]{0,80}\band\s+(?:proceed|continue)\b`),
		regexp.MustCompile(`(?i)^next(?:\s+step)?:\s+` + `(?:` + narrationBaseVerb + `|` + narrationGerundVerb + `)` + `\b`),
	}

	// Subordinate conjunctions separate the main clause from an embedded clause
	// ("Checking why the probe failed", "One final check since /ready was warming")
	// so verbs inside the subordinate clause do not trip the result-predicate guard.
	narrationSubordinateRe = regexp.MustCompile(`(?i)\b(?:why|if|whether|that|since|because|after|before|while|when|where|which|for|until|to)\b`)

	// Finite result predicates indicate a completed factual statement whose
	// subject happens to be a gerund or check noun ("Checking the journal showed
	// zero errors.", "Retrying with sudo worked.", "One final check passed.").
	narrationResultPredicateRe = regexp.MustCompile(`(?i)\b(?:showed|shows|returned|returns|confirmed|confirms|found|produced|gave|worked|works|failed|fails|passed|passes|succeeded|took|takes|caused|means|completed|finished|resolved)\b`)
)

func endsWithQuestion(text string) bool {
	trimmed := strings.TrimRight(text, " \t\r\n\"'`*_)]")
	return strings.HasSuffix(trimmed, "?")
}

func hasMarkdownHeading(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		if narrationHeadingRe.MatchString(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

func hasNarrationExclusion(text string) bool {
	if endsWithQuestion(text) || hasMarkdownHeading(text) {
		return true
	}
	for _, pat := range narrationExclusionPatterns {
		if pat.MatchString(text) {
			return true
		}
	}
	return false
}

// cleanNarrationCandidate strips leading bullets/markdown wrappers and emphasis
// markers around leading words so "**Checking** ..." and "`Retrying` ..."
// normalize cleanly before matching.
func cleanNarrationCandidate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, " \t\r\n-*_`>•→—–")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "*", "")
	// Strip a trailing backtick on a wrapped leading word (e.g. "`Retrying` with sudo").
	if idx := strings.IndexByte(s, '`'); idx > 0 {
		prefix := s[:idx]
		if !strings.ContainsAny(prefix, " \t") {
			s = prefix + s[idx+1:]
		}
	}
	return strings.TrimSpace(s)
}

func hasFiniteResultPredicate(candidate string) bool {
	head := candidate
	if loc := narrationSubordinateRe.FindStringIndex(candidate); loc != nil {
		head = candidate[:loc[0]]
	}
	return narrationResultPredicateRe.MatchString(head)
}

func trailingNarrationCandidates(text string) []string {
	parts := narrationSentenceSplitRe.Split(text, -1)
	lastSentence := ""
	for i := len(parts) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(parts[i]); s != "" {
			lastSentence = s
			break
		}
	}
	if lastSentence == "" {
		return nil
	}
	candidates := []string{lastSentence}
	clauseParts := narrationClauseSplitRe.Split(lastSentence, -1)
	if len(clauseParts) > 1 {
		for i := len(clauseParts) - 1; i >= 0; i-- {
			if c := strings.TrimSpace(clauseParts[i]); c != "" {
				if c != lastSentence {
					candidates = append(candidates, c)
				}
				break
			}
		}
	}
	return candidates
}

// looksLikePrematureNarration reports whether a no-tool assistant reply looks
// like a short progress note announcing an immediate unexecuted tool action
// ("Checking ...", "Retrying with sudo.", "re-testing ...", "One final
// readiness check ...", "I'll carry the checklist inline and proceed...").
// Real completions, multi-section reports, questions, and operator approval
// gates return false.
func looksLikePrematureNarration(text string) bool {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > narrationMaxLen {
		return false
	}
	if hasNarrationExclusion(t) {
		return false
	}
	for _, raw := range trailingNarrationCandidates(t) {
		cand := cleanNarrationCandidate(raw)
		if cand == "" {
			continue
		}
		if narrationLeadingGerundRe.MatchString(cand) && !hasFiniteResultPredicate(cand) {
			return true
		}
		if narrationOneFinalCheckRe.MatchString(cand) && !hasFiniteResultPredicate(cand) {
			return true
		}
		for _, pat := range narrationIntentPatterns {
			if pat.MatchString(cand) {
				return true
			}
		}
	}
	return false
}

// continuePrematureNarration appends a bounded continuation nudge when a model
// with tools available stops on mid-action narration without emitting any tool
// calls. It leaves the last round alone so the round cap still ends the turn,
// and skips stacking immediately after another no-tool nudge was ignored.
func continuePrematureNarration(hasTools, prevRoundNudgedByOther bool, nudgeCount, round, maxRounds int, assistant string, messages *[]Message) bool {
	if !hasTools || prevRoundNudgedByOther || nudgeCount >= maxNarrationNudges {
		return false
	}
	if maxRounds > 0 && round >= maxRounds-1 {
		return false
	}
	if !looksLikePrematureNarration(assistant) {
		return false
	}
	*messages = append(*messages,
		Message{Role: "assistant", Content: assistant},
		Message{Role: "user", Content: narrationNudge()},
	)
	return true
}
