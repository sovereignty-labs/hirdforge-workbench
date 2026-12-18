package tools

import (
	"fmt"
	"strings"
)

// M3 — Edit replacer cascade (BUILDER_HARNESS §M3).
//
// Quantized local models emit slightly-imprecise old_str: internal whitespace
// collapsed, or leading indentation dropped. When the intent is unambiguous the
// edit should be absorbed; when it isn't, it must FAIL WITH COACHING, never
// guess. Strategies, tried in order, uniqueness enforced at each:
//  1. exact match
//  2. whitespace-normalized — internal runs of spaces/tabs collapsed (indentation
//     still significant)
//  3. indentation-flexible — leading indentation ignored for matching, and the
//     file's actual indentation re-applied to the replacement
//
// Replacement always preserves the FILE's formatting: the fuzzy strategies locate
// the block in the file and substitute new_str there, so the model's imprecise
// whitespace never overwrites the file. The set starts at three and grows from
// our own rescue telemetry, not a ported list.

func leadingIndent(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

// collapseInternalWS keeps leading indentation but collapses internal whitespace
// runs to a single space (and trims trailing) — indentation-sensitive,
// internal-whitespace-insensitive. This is strategy 2's comparison key.
func collapseInternalWS(s string) string {
	s = strings.TrimRight(s, "\r")
	lead := leadingIndent(s)
	rest := strings.TrimRight(s[len(lead):], " \t")
	if rest == "" {
		return lead
	}
	if !strings.ContainsRune(rest, '\t') && !strings.Contains(rest, "  ") {
		if lead == "" {
			return rest
		}
		return lead + rest
	}
	var b strings.Builder
	b.Grow(len(rest))
	inWS := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == ' ' || c == '\t' {
			if !inWS {
				b.WriteByte(' ')
				inWS = true
			}
			continue
		}
		inWS = false
		b.WriteByte(c)
	}
	return lead + b.String()
}

// stripIndent drops leading indentation only — indentation-insensitive,
// internal-whitespace-sensitive. Strategy 3's comparison key.
func stripIndent(s string) string {
	return strings.TrimLeft(strings.TrimRight(s, "\r"), " \t")
}

// editResult carries the outcome of a replacer cascade.
type editResult struct {
	Updated  string
	Strategy string // "exact" | "whitespace" | "indent"
}

const maxAmbiguityHints = 5

type matchLocation struct {
	line int // 1-based line number
	col  int // 1-based byte offset within line
}

// errEditNotFound and errEditAmbiguous distinguish the two failure modes so the
// tool can coach appropriately.
type editMatchError struct {
	ambiguous bool
	count     int
	locations []matchLocation // up to maxAmbiguityHints actual match locations
}

func (e *editMatchError) Error() string {
	if e.ambiguous {
		return fmt.Sprintf("old_str matches %d places", e.count)
	}
	return "old_str not found"
}

// findMatchLocations counts non-overlapping occurrences of oldStr in content
// (matching strings.Count semantics) and captures up to maxLocs 1-based
// line/column locations in a single pass.
func findMatchLocations(content, oldStr string, maxLocs int) (int, []matchLocation) {
	if oldStr == "" {
		return 0, nil
	}
	count := 0
	var locs []matchLocation
	pos := 0
	line := 1
	lastLineStart := 0
	for {
		idx := strings.Index(content[pos:], oldStr)
		if idx < 0 {
			break
		}
		absIdx := pos + idx
		count++
		if len(locs) < maxLocs {
			seg := content[pos:absIdx]
			if nl := strings.Count(seg, "\n"); nl > 0 {
				line += nl
				lastLineStart = pos + strings.LastIndexByte(seg, '\n') + 1
			}
			locs = append(locs, matchLocation{
				line: line,
				col:  absIdx - lastLineStart + 1,
			})
		}
		nextPos := absIdx + len(oldStr)
		if len(locs) < maxLocs {
			matchSeg := content[absIdx:nextPos]
			if nl := strings.Count(matchSeg, "\n"); nl > 0 {
				line += nl
				lastLineStart = absIdx + strings.LastIndexByte(matchSeg, '\n') + 1
			}
		}
		pos = nextPos
	}
	return count, locs
}

// applyReplacerCascade runs the strategies in order and returns the first
// UNIQUE match's result. An ambiguous match at any level fails immediately (no
// falling through to a looser strategy that might match elsewhere) — looseness
// must never turn one ambiguous edit into a confident wrong one.
func applyReplacerCascade(content, oldStr, newStr string) (editResult, error) {
	if oldStr == "" {
		return editResult{}, &editMatchError{}
	}
	// Strategy 1: exact.
	if c, locs := findMatchLocations(content, oldStr, maxAmbiguityHints); c == 1 {
		return editResult{Updated: strings.Replace(content, oldStr, newStr, 1), Strategy: "exact"}, nil
	} else if c > 1 {
		return editResult{}, &editMatchError{ambiguous: true, count: c, locations: locs}
	}

	lines := splitFileLines(content)
	oldLines := splitTrimmedSingleTrailingEOL(oldStr)
	if len(oldLines) == 0 || (len(oldLines) == 1 && oldLines[0] == "") {
		return editResult{}, &editMatchError{}
	}
	fileTexts := make([]string, len(lines))
	for i, l := range lines {
		fileTexts[i] = l.text
	}

	for _, strat := range []struct {
		name     string
		norm     func(string) string
		reindent bool
	}{
		{"whitespace", collapseInternalWS, false},
		{"indent", stripIndent, true},
	} {
		starts := blockMatches(fileTexts, oldLines, strat.norm)
		if len(starts) > 1 {
			limit := len(starts)
			if limit > maxAmbiguityHints {
				limit = maxAmbiguityHints
			}
			locs := make([]matchLocation, limit)
			for i := 0; i < limit; i++ {
				locs[i] = matchLocation{line: starts[i] + 1, col: 1}
			}
			return editResult{}, &editMatchError{ambiguous: true, count: len(starts), locations: locs}
		}
		if len(starts) == 1 {
			out := replaceBlock(content, lines, starts[0], oldLines, newStr, strat.reindent)
			return editResult{Updated: out, Strategy: strat.name}, nil
		}
	}
	return editResult{}, &editMatchError{}
}

func splitTrimmedSingleTrailingEOL(s string) []string {
	if strings.HasSuffix(s, "\r\n") {
		s = strings.TrimSuffix(s, "\r\n")
	} else {
		s = strings.TrimSuffix(s, "\n")
	}
	out := strings.Split(s, "\n")
	for i, l := range out {
		out[i] = strings.TrimRight(l, "\r")
	}
	return out
}

type fileLine struct {
	text  string
	start int
	end   int
	eol   string // "\r\n", "\n", or "" for an unterminated final line
}

func splitFileLines(content string) []fileLine {
	if content == "" {
		return nil
	}
	var lines []fileLine
	pos := 0
	for pos < len(content) {
		rel := strings.IndexByte(content[pos:], '\n')
		if rel < 0 {
			lines = append(lines, fileLine{
				text:  content[pos:],
				start: pos,
				end:   len(content),
				eol:   "",
			})
			break
		}
		nlIdx := pos + rel
		textEnd := nlIdx
		eol := "\n"
		if nlIdx > pos && content[nlIdx-1] == '\r' {
			textEnd = nlIdx - 1
			eol = "\r\n"
		}
		lines = append(lines, fileLine{
			text:  content[pos:textEnd],
			start: pos,
			end:   textEnd,
			eol:   eol,
		})
		pos = nlIdx + 1
	}
	return lines
}

// blockMatches returns the start indices of every contiguous run of fileLines
// whose per-line normalization equals the normalized pattern.
func blockMatches(fileLines, patLines []string, norm func(string) string) []int {
	if len(patLines) == 0 || len(patLines) > len(fileLines) {
		return nil
	}
	normPat := make([]string, len(patLines))
	for i, l := range patLines {
		normPat[i] = norm(l)
	}
	var starts []int
	for i := 0; i+len(patLines) <= len(fileLines); i++ {
		match := true
		for j := range patLines {
			if norm(fileLines[i+j]) != normPat[j] {
				match = false
				break
			}
		}
		if match {
			starts = append(starts, i)
		}
	}
	return starts
}

// replaceBlock substitutes new_str for the matched byte span of content,
// preserving the file's per-line EOLs (including mixed LF/CRLF) and terminal
// newline state. When reindent is set (strategy 3), the file's extra leading
// indentation — the part of the file line's indent beyond what old_str carried
// — is prepended to each non-blank new_str line, so a dedented replacement lands
// at the file's depth.
func replaceBlock(content string, lines []fileLine, start int, oldLines []string, newStr string, reindent bool) string {
	endIdx := start + len(oldLines) - 1
	spanStart := lines[start].start
	spanEnd := lines[endIdx].end

	if newStr == "" {
		if lines[endIdx].eol != "" {
			spanEnd += len(lines[endIdx].eol)
		} else if start > 0 {
			spanStart = lines[start-1].end
		}
		return content[:spanStart] + content[spanEnd:]
	}

	defaultEOL := dominantEOL(lines[start : endIdx+1])
	if defaultEOL == "" {
		defaultEOL = dominantEOL(lines)
	}
	if defaultEOL == "" {
		defaultEOL = "\n"
	}

	newLines := splitTrimmedSingleTrailingEOL(newStr)
	if reindent {
		newLines = reindentLines(newLines, leadingIndent(lines[start].text), leadingIndent(oldLines[0]))
	}

	var b strings.Builder
	b.Grow(spanStart + len(newStr) + len(content) - spanEnd + 16)
	b.WriteString(content[:spanStart])
	for i, ln := range newLines {
		b.WriteString(ln)
		if i+1 < len(newLines) {
			sep := defaultEOL
			if start+i < endIdx && lines[start+i].eol != "" {
				sep = lines[start+i].eol
			}
			b.WriteString(sep)
		}
	}
	b.WriteString(content[spanEnd:])
	return b.String()
}

func dominantEOL(lines []fileLine) string {
	lf, crlf := 0, 0
	first := ""
	for _, l := range lines {
		switch l.eol {
		case "\n":
			lf++
			if first == "" {
				first = "\n"
			}
		case "\r\n":
			crlf++
			if first == "" {
				first = "\r\n"
			}
		}
	}
	if crlf > lf {
		return "\r\n"
	}
	if lf > crlf {
		return "\n"
	}
	return first
}

// reindentLines prepends the file's extra indentation to each non-blank line,
// but only when old_str's indent is a clean prefix of the file's (the dedent
// case). Otherwise it leaves new_str untouched — never guess at mixed tabs/spaces.
func reindentLines(newLines []string, fileIndent, oldIndent string) []string {
	if !strings.HasPrefix(fileIndent, oldIndent) {
		return newLines
	}
	extra := fileIndent[len(oldIndent):]
	if extra == "" {
		return newLines
	}
	out := make([]string, len(newLines))
	for i, l := range newLines {
		if strings.TrimSpace(l) == "" {
			out[i] = l
			continue
		}
		out[i] = extra + l
	}
	return out
}
