package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// Mode preservation: the native write/edit tools used to hardcode 0644 through
// atomicWriteFile, so editing a 0755 script silently stripped +x (100755 =>
// 100644) and editing a 0600 file silently widened it to 0644. Both tools now
// preserve an existing file's permission bits and only use 0644 for brand-new
// files.

func TestEditPreservesExecutableMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho old\n"), 0755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "run.sh", "old_str": "echo old", "new_str": "echo new",
	})
	if res.Error != "" {
		t.Fatalf("edit: %s", res.Error)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("edit stripped exec bit: perm = %o, want 0755", got)
	}
	b, _ := os.ReadFile(p)
	if string(b) != "#!/bin/sh\necho new\n" {
		t.Errorf("content = %q", string(b))
	}
}

func TestEditPreservesRestrictiveMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(p, []byte("alpha"), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := NewEditTool(dir).Execute(map[string]interface{}{
		"path": "secret.txt", "old_str": "alpha", "new_str": "omega",
	})
	if res.Error != "" {
		t.Fatalf("edit: %s", res.Error)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("edit widened restrictive mode: perm = %o, want 0600", got)
	}
}

func TestWriteOverExistingPreservesMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(p, []byte("old"), 0755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := NewWriteTool(dir).Execute(map[string]interface{}{"path": "script.sh", "content": "new"})
	if res.Error != "" {
		t.Fatalf("write: %s", res.Error)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("write over existing file stripped mode: perm = %o, want 0755", got)
	}
}

func TestWriteNewFileUsesDefaultMode(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "brand-new.txt")
	res := NewWriteTool(dir).Execute(map[string]interface{}{"path": "brand-new.txt", "content": "hello"})
	if res.Error != "" {
		t.Fatalf("write: %s", res.Error)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("new file perm = %o, want 0644 default", got)
	}
}
