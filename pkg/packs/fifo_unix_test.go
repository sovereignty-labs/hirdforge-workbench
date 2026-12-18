//go:build unix

package packs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// within fails the test (instead of hanging the whole run) if f blocks.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked for %s: a FIFO must be rejected without opening it", what, d)
	}
}

func TestDiscoverPacks_FIFOManifestsDoNotHang(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "fifo.workbench-pack.json"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "dir", ManifestFileName), 0o600); err != nil {
		t.Fatal(err)
	}
	mkPack(t, root, "good", "good-pack", "Good")

	var (
		got   []LoadedPack
		warns []LoadWarning
	)
	within(t, 5*time.Second, "DiscoverPacks", func() {
		got, warns = DiscoverPacks([]PackRoot{{Source: SourceUser, Path: root}})
	})
	if len(got) != 1 || got[0].Manifest.ID != "good-pack" {
		t.Fatalf("only the regular pack may load, got %+v", got)
	}
	seen := map[string]bool{}
	for _, w := range warns {
		if w.Kind == WarnInvalid {
			seen[filepath.Base(w.Path)] = true
		}
	}
	if !seen["fifo.workbench-pack.json"] || !seen["dir"] {
		t.Errorf("both FIFO packs must be reported as invalid, got %v", warns)
	}
}

func TestReadRegular_RejectsFIFOPromptly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	within(t, 5*time.Second, "readRegular", func() {
		if _, err := readRegular(p, 1024); err == nil {
			t.Error("expected a non-regular-file error")
		}
	})
}
