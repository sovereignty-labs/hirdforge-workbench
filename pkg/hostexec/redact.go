package hostexec

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// Redact scrubs every injected secret value (plus common encodings: trimmed,
// standard/raw/URL base64, URL-escaped, JSON-escaped, and non-trivial
// individual lines) from text, replacing matches with [REDACTED:<ENV_KEY>].
// Moved unchanged from D56's redactHostExecSecrets (D57 §3.7).
func Redact(text string, secrets map[string]string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	type replacement struct {
		needle string
		mask   string
	}
	var reps []replacement
	seen := make(map[string]bool)
	add := func(needle, mask string) {
		if needle == "" || seen[needle] {
			return
		}
		seen[needle] = true
		reps = append(reps, replacement{needle: needle, mask: mask})
	}

	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, envKey := range keys {
		val := secrets[envKey]
		if val == "" {
			continue
		}
		mask := "[REDACTED:" + envKey + "]"
		add(val, mask)
		trimmed := strings.TrimSpace(val)
		if trimmed != "" {
			add(trimmed, mask)
		}
		if len(val) >= 4 {
			add(base64.StdEncoding.EncodeToString([]byte(val)), mask)
			add(base64.RawStdEncoding.EncodeToString([]byte(val)), mask)
			add(base64.URLEncoding.EncodeToString([]byte(val)), mask)
			add(base64.RawURLEncoding.EncodeToString([]byte(val)), mask)
			add(url.QueryEscape(val), mask)
			if jb, err := json.Marshal(val); err == nil && len(jb) >= 2 {
				add(string(jb[1:len(jb)-1]), mask)
			}
		}
		if trimmed != "" && trimmed != val && len(trimmed) >= 4 {
			add(base64.StdEncoding.EncodeToString([]byte(trimmed)), mask)
			add(base64.RawStdEncoding.EncodeToString([]byte(trimmed)), mask)
			add(url.QueryEscape(trimmed), mask)
		}
		if strings.Contains(val, "\n") {
			for _, line := range strings.Split(val, "\n") {
				l := strings.TrimSpace(line)
				if len(l) >= 6 {
					add(l, mask)
				}
			}
		}
	}

	// Replace longest needles first so encoded forms are redacted cleanly.
	sort.Slice(reps, func(i, j int) bool {
		if len(reps[i].needle) != len(reps[j].needle) {
			return len(reps[i].needle) > len(reps[j].needle)
		}
		return reps[i].needle < reps[j].needle
	})

	out := text
	for _, r := range reps {
		if strings.Contains(out, r.needle) {
			out = strings.ReplaceAll(out, r.needle, r.mask)
		}
	}
	return out
}
