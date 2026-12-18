package hostexec

// Parity: frozen copy of D56's cmd/workbench-server redactHostExecSecrets and
// hostExecCatastrophic (pre-D57). The shared package must behave identically.

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"testing"
)

func legacyRedact(text string, secrets map[string]string) string {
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

func legacyCatastrophic(cmd, cwd string) string {
	frags := []string{"state.sqlite", "sealed-keychain", "/etc/workbench-auth", "workbench-tls", "antigravity-oauth-token", "opencode.db", "hirdforge_workbench_keyring_key"}
	for _, field := range []string{cmd, cwd} {
		low := strings.ToLower(field)
		for _, frag := range frags {
			if strings.Contains(low, frag) {
				return "workbench internal state/secret access: " + frag
			}
		}
	}
	low := strings.ToLower(cmd)
	if strings.Contains(low, "mkfs") {
		return "write to a block device"
	}
	if strings.Contains(low, "of=/dev/") && !strings.Contains(low, "of=/dev/null") {
		return "write to a block device"
	}
	return ""
}

func TestRedactParityWithD56(t *testing.T) {
	secrets := []map[string]string{
		{"A": "hunter2secret"},
		{"A": "  padded-secret \n", "B": "x"},
		{"TOK": "line-one-secret\nline-two-secret\n"},
		{"K": "p@ss w/ \"quotes\" & more"},
		{"K": "abc", "L": "abcdef-longer"},
	}
	for _, sec := range secrets {
		var parts []string
		for k, v := range sec {
			parts = append(parts, v, strings.TrimSpace(v),
				base64.StdEncoding.EncodeToString([]byte(v)),
				base64.RawURLEncoding.EncodeToString([]byte(v)),
				url.QueryEscape(v))
			if jb, err := json.Marshal(v); err == nil {
				parts = append(parts, string(jb))
			}
			parts = append(parts, "[REDACTED:"+k+"]")
		}
		sort.Strings(parts)
		text := strings.Join(parts, " | ") + " clean tail"
		if got, want := Redact(text, sec), legacyRedact(text, sec); got != want {
			t.Fatalf("redact diverges:\n got %q\nwant %q", got, want)
		}
	}
	if Redact("", map[string]string{"A": "x"}) != "" || Redact("t", nil) != "t" {
		t.Fatal("empty-input behaviour changed")
	}
}

func TestCatastrophicParityWithD56(t *testing.T) {
	cases := [][2]string{
		{"ls", "/tmp"}, {"cat state.sqlite", ""}, {"ls", "/data/sealed-keychain"},
		{"mkfs.ext4 /dev/sda", ""}, {"dd if=a of=/dev/sda", ""}, {"dd if=a of=/dev/null", ""},
		{"cat /etc/WORKBENCH-AUTH/x", ""}, {"docker restart caddy", "/srv/kws-ai-ops"},
		{"echo hirdforge_workbench_keyring_key", ""},
	}
	for _, c := range cases {
		if got, want := Catastrophic(c[0], c[1]), legacyCatastrophic(c[0], c[1]); got != want {
			t.Errorf("%v: got %q want %q", c, got, want)
		}
	}
}
