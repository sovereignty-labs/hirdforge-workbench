package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTruncateUTF8RuneSafe is the P2-2 (Audit #7) regression: the tool-output
// truncation sites previously sliced raw bytes (out[:500]), which could cut a
// multi-byte rune in half and hand the model invalid UTF-8. truncateUTF8
// backs off to a rune boundary instead.
func TestTruncateUTF8RuneSafe(t *testing.T) {
	cases := []string{
		"你好世界，这是一个足够长的中文字符串用来测试截断行为是否正确工作着",
		"emoji 🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀 and more text beyond the limit",
		"mixed ASCII and 中文 and 🚀 together in one string",
		strings.Repeat("界", 500),
		"plain ascii output that is longer than five hundred bytes for sure for sure for sure ok",
	}
	for _, s := range cases {
		for _, maxBytes := range []int{1, 2, 3, 4, 7, 499, 500, 501, 1000} {
			res := truncateUTF8(s, maxBytes)
			if len(res) > maxBytes {
				t.Errorf("truncateUTF8(%q, %d) = %d bytes, want <= %d", short(s), maxBytes, len(res), maxBytes)
			}
			if !utf8.ValidString(res) {
				t.Errorf("truncateUTF8(%q, %d) produced invalid UTF-8: %q", short(s), maxBytes, res)
			}
		}
	}
	if got := truncateUTF8("short", 500); got != "short" {
		t.Errorf("string under the cap must pass through untouched: %q", got)
	}
	if got := truncateUTF8("", 500); got != "" {
		t.Errorf("empty string must pass through untouched: %q", got)
	}
}

func short(s string) string {
	if len(s) > 24 {
		return s[:24] + "..."
	}
	return s
}
