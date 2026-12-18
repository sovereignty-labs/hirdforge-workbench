package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Manifest is a harness plugin (HARNESS_PLUGINS_DESIGN §3.1): data that
// names a driver and how to launch the harness. Adding an ACP-speaking
// harness is a manifest, not code.
type Manifest struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Driver   string   `json:"driver"` // acp
	Command  string   `json:"command"`
	Args     []string `json:"args,omitempty"`
	License  string   `json:"license,omitempty"`
	Homepage string   `json:"homepage,omitempty"`
	// Env is the harness's environment, templated (Render). A value may be
	// a string or any JSON value; a non-string is rendered and then
	// serialized, for harnesses configured by a JSON env var.
	Env map[string]json.RawMessage `json:"env,omitempty"`
	// Secrets are env entries whose values are never logged or echoed.
	Secrets map[string]string `json:"secrets,omitempty"`
	// ModelPrefix maps a Workbench model name onto the harness's model
	// config option value ("workbench/" → "workbench/worker").
	ModelPrefix string `json:"model_prefix,omitempty"`
	// FirstRunMarker is a path under the harness state dir that exists once
	// the harness has done its one-time setup. While it is missing, the
	// probe and the first turn say so.
	FirstRunMarker string `json:"first_run_marker,omitempty"`
	// AuthMethod, when non-empty (e.g. "oauth-personal" for Antigravity),
	// causes the ACP driver to call `authenticate` after `initialize` before
	// `session/new`.
	AuthMethod string `json:"auth_method,omitempty"`
	// Sandbox paths are the extra trees Landlock grants this harness (H3).
	Sandbox struct {
		ExtraRead         []string `json:"extra_read,omitempty"`
		ExtraWrite        []string `json:"extra_write,omitempty"`
		ExtraPorts        []uint16 `json:"extra_ports,omitempty"`
		AllowEphemeralTCP bool     `json:"allow_ephemeral_tcp,omitempty"`
	} `json:"sandbox,omitempty"`

	// Source is where the manifest came from ("builtin" or a file path).
	Source string `json:"-"`
}

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// Validate checks a manifest is usable. The native id is reserved.
func (m Manifest) Validate() error {
	switch {
	case !idPattern.MatchString(m.ID):
		return fmt.Errorf("manifest id %q: lowercase letters, digits and dashes, 2-32 characters", m.ID)
	case m.ID == NativeID:
		return fmt.Errorf("manifest id %q is reserved for the in-tree loop", m.ID)
	case m.Driver != "acp":
		return fmt.Errorf("manifest %s: driver %q is not supported (acp)", m.ID, m.Driver)
	case strings.TrimSpace(m.Command) == "":
		return fmt.Errorf("manifest %s: command is required", m.ID)
	case m.Name == "":
		return fmt.Errorf("manifest %s: name is required", m.ID)
	}
	for k := range m.Secrets {
		if _, dup := m.Env[k]; dup {
			return fmt.Errorf("manifest %s: %s is both env and secret", m.ID, k)
		}
	}
	return nil
}

// ParseManifest decodes and validates one manifest. Unknown fields are an
// error: a typo in a policy-relevant field must not be ignored.
func ParseManifest(data []byte, source string) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("manifest %s: %w", source, err)
	}
	m.Source = source
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// LoadResult is the manifest set plus what went wrong loading it. Problems
// are reported, never silently dropped.
type LoadResult struct {
	Manifests []Manifest
	// Overridden lists builtin ids an operator file replaced.
	Overridden []string
	Problems   []error
}

// LoadManifests merges the builtin manifests with the operator's directory
// (*.json); an operator manifest replaces a builtin with the same id.
func LoadManifests(builtin map[string][]byte, dir string) LoadResult {
	var res LoadResult
	byID := map[string]Manifest{}
	names := make([]string, 0, len(builtin))
	for n := range builtin {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		m, err := ParseManifest(builtin[n], "builtin:"+n)
		if err != nil {
			res.Problems = append(res.Problems, err)
			continue
		}
		byID[m.ID] = m
	}
	if dir != "" {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			res.Problems = append(res.Problems, fmt.Errorf("harness dir %s: %w", dir, err))
		}
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
				continue
			}
			p := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				res.Problems = append(res.Problems, fmt.Errorf("manifest %s: %w", p, err))
				continue
			}
			m, err := ParseManifest(data, p)
			if err != nil {
				res.Problems = append(res.Problems, err)
				continue
			}
			if prev, ok := byID[m.ID]; ok && strings.HasPrefix(prev.Source, "builtin:") {
				res.Overridden = append(res.Overridden, m.ID)
			}
			byID[m.ID] = m
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		res.Manifests = append(res.Manifests, byID[id])
	}
	return res
}

// Vars are the template values for one turn. Templates are {{name}}.
type Vars map[string]string

var tmpl = regexp.MustCompile(`\{\{\s*([a-z_.]+)\s*\}\}`)

// expand substitutes {{name}}; an unknown name is an error, never empty.
func expand(s string, v Vars) (string, error) {
	var missing []string
	out := tmpl.ReplaceAllStringFunc(s, func(m string) string {
		name := tmpl.FindStringSubmatch(m)[1]
		val, ok := v[name]
		if !ok {
			missing = append(missing, name)
			return m
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("unknown template value(s): %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// expandJSON substitutes inside every string (keys included) of a JSON value.
func expandJSON(x any, v Vars) (any, error) {
	switch t := x.(type) {
	case string:
		return expand(t, v)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			r, err := expandJSON(e, v)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			nk, err := expand(k, v)
			if err != nil {
				return nil, err
			}
			r, err := expandJSON(e, v)
			if err != nil {
				return nil, err
			}
			out[nk] = r
		}
		return out, nil
	default:
		return x, nil
	}
}

// Render produces the harness's environment entries ("K=V") for a turn:
// env first, then secrets. The second return lists the secret keys, so a
// caller can redact them.
func (m Manifest) Render(v Vars) (env []string, secretKeys []string, err error) {
	keys := make([]string, 0, len(m.Env))
	for k := range m.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var raw any
		if err := json.Unmarshal(m.Env[k], &raw); err != nil {
			return nil, nil, fmt.Errorf("manifest %s env %s: %w", m.ID, k, err)
		}
		r, err := expandJSON(raw, v)
		if err != nil {
			return nil, nil, fmt.Errorf("manifest %s env %s: %w", m.ID, k, err)
		}
		var val string
		if s, ok := r.(string); ok {
			val = s
		} else {
			b, err := json.Marshal(r)
			if err != nil {
				return nil, nil, fmt.Errorf("manifest %s env %s: %w", m.ID, k, err)
			}
			val = string(b)
		}
		env = append(env, k+"="+val)
	}
	skeys := make([]string, 0, len(m.Secrets))
	for k := range m.Secrets {
		skeys = append(skeys, k)
	}
	sort.Strings(skeys)
	for _, k := range skeys {
		val, err := expand(m.Secrets[k], v)
		if err != nil {
			return nil, nil, fmt.Errorf("manifest %s secret %s: %w", m.ID, k, err)
		}
		env = append(env, k+"="+val)
	}
	return env, skeys, nil
}
