package agent

import (
	"regexp"
	"strings"
)

// continueWorkNudge is the one user line sent when a completion-none
// session stops on a status ("Now measuring…") after tools have already
// run. It is not the PR/FAILED gate: a following plain answer finishes.
func continueWorkNudge() string {
	return "The request is still open. Finish it in this turn. If the answer was cut off, complete it. If a step is still open, call the tool. Do not stop on a partial answer or a handoff report."
}

// workVerb is an action the model is announcing rather than taking.
// "leave" and "know" are absent on purpose: "I'll leave the commit to you"
// and "Let me know" are finished answers.
const workVerb = `(?:measur(?:e|ing)|check(?:ing)?|read(?:ing)?|look(?:ing)?|writ(?:e|ing)|updat(?:e|ing)|gather(?:ing)?|inspect(?:ing)?|run(?:ning)?|verify(?:ing)?|collect(?:ing)?|add(?:ing)?|edit(?:ing)?|fix(?:ing)?|search(?:ing)?|find(?:ing)?|list(?:ing)?|confirm(?:ing)?|record(?:ing)?|strip(?:ping)?|compar(?:e|ing))`

var replyContinuesPatterns = []*regexp.Regexp{
	// "…are live. Now measuring the details…"
	regexp.MustCompile(`(?i)(?:^|[.!?]\s+)now\s+(?:i'm\s+|i\s+am\s+)?` + workVerb + `\b`),
	// "Let me read FACTS.md." / "I'll check the versions." / "about to measure"
	regexp.MustCompile(`(?i)\b(?:let me|i'll|i will|about to|going to)\s+` + workVerb + `\b`),
	regexp.MustCompile(`(?i)\b(?:still need to|still have to|have not yet|haven't yet)\b`),
	regexp.MustCompile(`(?i)\bnext,?\s+i(?:'ll|\s+will)\b`),
	regexp.MustCompile(`(?i)(?:^|[.!?]\s+)next:\s+` + workVerb + `\b`),
}

// isHandoffReport reports the WHY/DONE/REMAINING stop report. A later turn
// copies that shape from the transcript and ends there. A finished answer
// does not carry both headings.
func isHandoffReport(text string) bool {
	upper := strings.ToUpper(text)
	return strings.Contains(upper, "WHY:") && strings.Contains(upper, "REMAINING:")
}

// replyLooksCutOff reports an answer that stopped mid-structure. A finished
// answer ends on a closed sentence or a table that has a data row. The verb
// list elsewhere is frozen; this check is structural only.
func replyLooksCutOff(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	if strings.Count(text, "```")%2 == 1 {
		return true
	}
	if endsOpen(text) {
		return true
	}
	lines := strings.Split(text, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return false
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	if isBareHeading(last) || isDanglingListMarker(last) {
		return true
	}
	if !isTableRow(last) {
		return false
	}
	rows := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if !isTableRow(lines[i]) {
			break
		}
		rows++
	}
	if rows < 2 {
		return true
	}
	return rows == 2 && isTableRule(lines[len(lines)-1])
}

// endsOpen reports a reply whose last character is still introducing the
// next words. A period, question mark, or finished table cell is closed.
func endsOpen(text string) bool {
	text = strings.TrimRight(text, " \t\r\n")
	if text == "" {
		return false
	}
	switch text[len(text)-1] {
	case ':', ',', '(', '[':
		return true
	default:
		return false
	}
}

func isBareHeading(line string) bool {
	line = strings.TrimSpace(line)
	i := 0
	for i < len(line) && line[i] == '#' {
		i++
	}
	if i == 0 || i > 6 {
		return false
	}
	if i == len(line) {
		return true
	}
	return line[i] == ' ' || line[i] == '\t'
}

func isDanglingListMarker(line string) bool {
	line = strings.TrimSpace(line)
	switch line {
	case "-", "*", "+":
		return true
	}
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	return i > 0 && i == len(line)-1 && (line[i] == '.' || line[i] == ')')
}

func isTableRow(line string) bool {
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "|") && strings.HasSuffix(line, "|") && strings.Count(line, "|") >= 2
}

func isTableRule(line string) bool {
	for _, cell := range strings.Split(strings.Trim(line, "|"), "|") {
		cell = strings.TrimSpace(cell)
		if cell == "" {
			return false
		}
		for _, r := range cell {
			if r != '-' && r != ':' {
				return false
			}
		}
	}
	return true
}

// replySaysWorkContinues reports whether a no-tool reply is a status of
// remaining work rather than an answer. A finished sentence that merely
// mentions the past ("I reviewed… nothing conclusive") is false.
func replySaysWorkContinues(content string) bool {
	text := strings.TrimSpace(content)
	if text == "" {
		return false
	}
	if isHandoffReport(text) || replyLooksCutOff(text) {
		return true
	}
	for _, pat := range replyContinuesPatterns {
		if pat.MatchString(text) {
			return true
		}
	}
	return false
}

// stoppedForLength reports a completion the server cut at the token budget.
// The prose can be a grammatical sentence and still be unfinished.
func stoppedForLength(finishReason string) bool {
	return strings.EqualFold(strings.TrimSpace(finishReason), "length")
}

// continueUnfinishedWork appends one nudge when a completion-none turn
// stops on a status line after tools have run, on a WHY/REMAINING handoff,
// on a structurally open answer, or on finish_reason length. alreadyNudged
// makes the second plain answer finish the turn. The last round is left
// alone so the cap still ends the turn. The PR gate is not involved.
func continueUnfinishedWork(completion string, hadToolCalls, alreadyNudged bool, round, maxRounds int, assistant, finishReason string, messages *[]Message) bool {
	if alreadyNudged || strings.TrimSpace(completion) != "none" {
		return false
	}
	if maxRounds > 0 && round >= maxRounds-1 {
		return false
	}
	length := stoppedForLength(finishReason)
	if !length && !replySaysWorkContinues(assistant) {
		return false
	}
	// A status line before any tool call can be a real answer ("I'll leave
	// the commit to you" is already excluded). A handoff, a cut-off
	// structure, or a budget cut is never the finish.
	if !hadToolCalls && !length && !isHandoffReport(assistant) && !replyLooksCutOff(assistant) {
		return false
	}
	*messages = append(*messages,
		Message{Role: "assistant", Content: assistant},
		Message{Role: "user", Content: continueWorkNudge()},
	)
	return true
}

// finishAfterContinue keeps the status line on the answer the turn returns.
// The live stream already showed it; the durable message is only this
// return value, so dropping it would erase the finding when the turn settles.
func finishAfterContinue(earlier, latest string) string {
	earlier = strings.TrimSpace(earlier)
	latest = strings.TrimSpace(latest)
	if earlier == "" || earlier == latest {
		return latest
	}
	if latest == "" {
		return earlier
	}
	return earlier + "\n\n" + latest
}
