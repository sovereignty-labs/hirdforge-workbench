package tools

import (
	"strings"
	"testing"
)

// O-MATADOR §4.5: the workhorse tool descriptions carry a single, consistent
// register — what the tool is for, what it returns, and when to prefer a
// dedicated tool over raw capability. Pin the load-bearing phrases so the
// register cannot silently regress to a bare "do X" one-liner.
func TestToolDescriptionsOneRegister(t *testing.T) {
	cases := map[string]struct {
		got  string
		must []string
	}{
		"read":  {got: (&ReadTool{}).Description(), must: []string{"line-number gutters", "Read-only", "Read a file before you edit it"}},
		"write": {got: (&WriteTool{}).Description(), must: []string{"Create or overwrite", "prefer edit"}},
		"exec":  {got: (&ExecTool{}).Description(), must: []string{"head+tail elided", "prefer the dedicated tools"}},
	}
	for name, c := range cases {
		for _, phrase := range c.must {
			if !strings.Contains(c.got, phrase) {
				t.Errorf("%s description missing %q: %q", name, phrase, c.got)
			}
		}
	}
}
