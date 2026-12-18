package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodManifest = `{
  "id": "demo",
  "name": "Demo",
  "driver": "acp",
  "command": "demo-agent",
  "args": ["acp"],
  "env": {
    "XDG_CONFIG_HOME": "{{state_dir}}/config",
    "DEMO_CONFIG": {"model": "wb/{{model}}", "models": {"{{model}}": {"name": "{{model}}"}}, "n": 3}
  },
  "secrets": {"DEMO_KEY": "{{endpoint.api_key}}"}
}`

func TestParseManifestValidates(t *testing.T) {
	if _, err := ParseManifest([]byte(goodManifest), "t"); err != nil {
		t.Fatalf("good manifest: %v", err)
	}
	cases := map[string]string{
		"reserved id":   `{"id":"native","name":"N","driver":"acp","command":"x"}`,
		"bad id":        `{"id":"Bad Id","name":"N","driver":"acp","command":"x"}`,
		"driver":        `{"id":"demo","name":"N","driver":"cli","command":"x"}`,
		"no command":    `{"id":"demo","name":"N","driver":"acp","command":" "}`,
		"unknown field": `{"id":"demo","name":"N","driver":"acp","command":"x","permisions":{}}`,
		"env + secret":  `{"id":"demo","name":"N","driver":"acp","command":"x","env":{"K":"a"},"secrets":{"K":"b"}}`,
	}
	for name, src := range cases {
		if _, err := ParseManifest([]byte(src), name); err == nil {
			t.Errorf("%s: accepted, want an error", name)
		}
	}
}

func TestRenderTemplatesStringsKeysAndJSON(t *testing.T) {
	m, err := ParseManifest([]byte(goodManifest), "t")
	if err != nil {
		t.Fatal(err)
	}
	env, secrets, err := m.Render(Vars{"state_dir": "/s", "model": "worker", "endpoint.api_key": "sekret"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
	}
	if got["XDG_CONFIG_HOME"] != "/s/config" || got["DEMO_KEY"] != "sekret" {
		t.Fatalf("env = %v", got)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got["DEMO_CONFIG"]), &cfg); err != nil {
		t.Fatalf("DEMO_CONFIG not JSON: %v", err)
	}
	if cfg["model"] != "wb/worker" || cfg["n"].(float64) != 3 {
		t.Fatalf("cfg = %v", cfg)
	}
	if _, ok := cfg["models"].(map[string]any)["worker"]; !ok {
		t.Fatalf("template in a key not expanded: %v", cfg["models"])
	}
	if len(secrets) != 1 || secrets[0] != "DEMO_KEY" {
		t.Fatalf("secret keys = %v", secrets)
	}
	// A missing value is an error, never an empty substitution.
	if _, _, err := m.Render(Vars{"state_dir": "/s", "model": "worker"}); err == nil || !strings.Contains(err.Error(), "endpoint.api_key") {
		t.Fatalf("missing var: err = %v", err)
	}
}

func TestLoadManifestsOverridesAndReports(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("demo.json", strings.Replace(goodManifest, `"Demo"`, `"Demo (mine)"`, 1))
	write("broken.json", `{"id":`)
	write("notes.txt", `ignored`)
	res := LoadManifests(map[string][]byte{"demo.json": []byte(goodManifest)}, dir)
	if len(res.Manifests) != 1 || res.Manifests[0].Name != "Demo (mine)" {
		t.Fatalf("manifests = %+v", res.Manifests)
	}
	if len(res.Overridden) != 1 || res.Overridden[0] != "demo" {
		t.Fatalf("overridden = %v", res.Overridden)
	}
	if len(res.Problems) != 1 || !strings.Contains(res.Problems[0].Error(), "broken.json") {
		t.Fatalf("problems = %v", res.Problems)
	}
	// A missing operator dir is not a problem.
	if r := LoadManifests(nil, filepath.Join(dir, "absent")); len(r.Problems) != 0 {
		t.Fatalf("absent dir problems = %v", r.Problems)
	}
}
