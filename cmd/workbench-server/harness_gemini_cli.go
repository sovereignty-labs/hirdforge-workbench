package main

// Gemini CLI adapter: `gemini -p <prompt> --output-format json` prints the
// turn's result as one JSON document: {"response": "...", "stats": {...}}.
// The document may be compact (one line) or pretty-printed (many), so the
// parser buffers until it decodes. Plain-text output is streamed as-is.
//
// Sign in with `gemini` interactive login, or export GEMINI_API_KEY.

import (
	"encoding/json"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// geminiJSONBufCap bounds the JSON-document accumulator so a malformed or
// hostile stream cannot grow it without limit (P2-1, Audit #7): 8 MiB is far
// past any real result document; past it the accumulator gives up on JSON and
// the remainder streams as plain text.
const geminiJSONBufCap = 8 << 20

// readOnlyTurnMode reports whether the turn must run read-only: spec.Mode
// "review" (a review-only turn), and the sandbox modes that carry it when the
// driver maps them.
func readOnlyTurnMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case "review", "read-only", "readonly":
		return true
	}
	return false
}

// dropArg returns args with every occurrence of v removed.
func dropArg(args []string, v string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a != v {
			out = append(out, a)
		}
	}
	return out
}

// GeminiCLIHarnessID is the registry id of the Gemini CLI adapter.
const GeminiCLIHarnessID = "gemini-cli"

// NewGeminiCLIHarness builds the Gemini CLI adapter.
func NewGeminiCLIHarness() harness.Harness {
	return NewOSSCLIHarness(ossCLIDriver{
		ID:       GeminiCLIHarnessID,
		Name:     "Gemini CLI",
		Binary:   "gemini",
		Homepage: "https://github.com/google-gemini/gemini-cli",
		License:  "Apache-2.0",
		BaseArgs: []string{"--output-format", "json", "--skip-trust", "--yolo"},
		AuthHint: "Run `gemini` once for the interactive login, or export GEMINI_API_KEY.",
		ModeArgs: func(mode string, base []string) (extra, baseOut []string) {
			if !readOnlyTurnMode(mode) {
				return nil, base
			}
			// P1-3 (Audit #7): review turns never run gemini in yolo mode
			// (auto-approved writes). gemini's non-interactive mode
			// (--output-format json) has no approval prompt, so the safe
			// non-auto-approve arg set is simply the base without --yolo:
			// tools then follow gemini's own guarded defaults instead of
			// every call being auto-approved.
			return nil, dropArg(base, "--yolo")
		},
		PromptArgs: func(prompt string) []string {
			return []string{"-p", prompt}
		},
		NewStream: func() func(line []byte, text func(string), done func(string)) {
			return newGeminiStreamParser()
		},
	})
}

// newGeminiStreamParser builds one turn's line parser. It buffers lines
// from the first "{" until a JSON document decodes (the result may be
// pretty-printed across lines); any other line is streamed as plain
// progress text. The decoded document's "response" is the turn's final
// answer.
func newGeminiStreamParser() func(line []byte, text func(string), done func(string)) {
	var buf []byte
	inDoc := false
	finish := func(doc []byte, text func(string), done func(string)) bool {
		var m map[string]any
		if err := json.Unmarshal(doc, &m); err != nil {
			return false
		}
		resp, _ := m["response"].(string)
		if resp != "" {
			text(resp + "\n")
			done(resp)
		}
		return true
	}
	return func(line []byte, text func(string), done func(string)) {
		s := trimNewline(line)
		if inDoc {
			if len(buf)+len(s)+1 > geminiJSONBufCap {
				// P2-1 (Audit #7): over the cap the stream is malformed
				// (or hostile). Stop buffering, flush what there is as
				// plain progress text, and never grow the buffer again —
				// memory stays bounded on garbage output.
				buf = nil
				inDoc = false
				text(s + "\n")
				return
			}
			buf = append(buf, s...)
			buf = append(buf, '\n')
			if finish(buf, text, done) {
				buf = nil
				inDoc = false
			}
			return
		}
		if s == "" {
			return
		}
		if s[0] == '{' {
			if len(s)+1 > geminiJSONBufCap {
				// One oversized line cannot be a result document; stream
				// it as plain text without buffering.
				text(s + "\n")
				return
			}
			buf = append(buf[:0], s...)
			buf = append(buf, '\n')
			inDoc = true
			if finish(buf, text, done) {
				buf = nil
				inDoc = false
			}
			return
		}
		// Plain progress text.
		text(s + "\n")
	}
}
