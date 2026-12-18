package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGitPathLockConcurrencyAndCleanup(t *testing.T) {
	s := &Server{}

	// Different keys must acquire concurrently without blocking each other.
	enteredA := make(chan struct{})
	enteredB := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		unlock := s.lockGitPath("/repo/wt-a")
		defer unlock()
		close(enteredA)
		<-release
	}()
	go func() {
		defer wg.Done()
		unlock := s.lockGitPath("/repo/wt-b")
		defer unlock()
		close(enteredB)
		<-release
	}()

	select {
	case <-enteredA:
	case <-time.After(2 * time.Second):
		t.Fatal("wt-a did not acquire lock")
	}
	select {
	case <-enteredB:
	case <-time.After(2 * time.Second):
		t.Fatal("wt-b blocked behind wt-a on distinct key")
	}
	close(release)
	wg.Wait()

	// Same key must serialize cleanly.
	var mu sync.Mutex
	active := 0
	maxActive := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := s.lockGitPath("/repo/shared")
			defer unlock()
			mu.Lock()
			active++
			if active > maxActive {
				maxActive = active
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
		}()
	}
	wg.Wait()
	if maxActive != 1 {
		t.Fatalf("same-key concurrency exceeded 1: got %d", maxActive)
	}

	// Refcounted map must clean up all entries once released.
	s.gitPathMu.Lock()
	remaining := len(s.gitPathLocks)
	s.gitPathMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected gitPathLocks map to be empty after release, got %d", remaining)
	}
}

func TestPackDiscoveryCacheAndInvalidation(t *testing.T) {
	dataDir := t.TempDir()
	projDir := t.TempDir()
	s := &Server{dataDir: dataDir}

	p1 := s.discoverPacksForProject(projDir)
	s.packCacheMu.Lock()
	if len(s.packCache) != 1 {
		s.packCacheMu.Unlock()
		t.Fatalf("expected 1 cached project entry, got %d", len(s.packCache))
	}
	firstTime := s.packCache[projDir].cachedAt
	s.packCacheMu.Unlock()

	// Second call hits cache without refreshing cachedAt.
	p2 := s.discoverPacksForProject(projDir)
	if len(p2) != len(p1) {
		t.Fatalf("pack count mismatch on cache hit: %d vs %d", len(p2), len(p1))
	}
	s.packCacheMu.Lock()
	secondTime := s.packCache[projDir].cachedAt
	s.packCacheMu.Unlock()
	if !secondTime.Equal(firstTime) {
		t.Fatalf("expected cache hit to keep cachedAt=%v, got %v", firstTime, secondTime)
	}

	// Creating a new pack directory under .workbench/packs must invalidate immediately.
	packDir := filepath.Join(projDir, ".workbench", "packs", "custom-pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schema_version":1,"id":"custom-pack","name":"Custom Pack","version":"1.0.0"}`
	if err := os.WriteFile(filepath.Join(packDir, "workbench-pack.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	p3 := s.discoverPacksForProject(projDir)
	foundCustom := false
	for _, pk := range p3 {
		if pk.Manifest.ID == "custom-pack" {
			foundCustom = true
			break
		}
	}
	if !foundCustom {
		t.Fatalf("expected cache invalidation to discover newly added custom-pack")
	}

	// Verify bounded entry cap.
	for i := 0; i < packCacheMaxEntries+10; i++ {
		dir := filepath.Join(projDir, "proj-"+string(rune('a'+(i%26)))+"-"+strings.Repeat("x", i/26+1))
		_ = s.discoverPacksForProject(dir)
	}
	s.packCacheMu.Lock()
	size := len(s.packCache)
	s.packCacheMu.Unlock()
	if size > packCacheMaxEntries {
		t.Fatalf("packCache exceeded cap: got %d > %d", size, packCacheMaxEntries)
	}
}

func TestRenderEventPayloadTruncation(t *testing.T) {
	huge := strings.Repeat("a", maxRenderEventValueLen+200)
	out := renderEventPayload(eventRefs{threadID: "t1"}, map[string]any{"body": huge})
	if !strings.Contains(out, "thread_id=t1") {
		t.Fatalf("missing thread_id in %q", out)
	}
	// truncateUTF8 is a hard byte bound with NO ellipsis: appending "..."
	// would push the rendered line past maxRenderEventValueLen.
	if !strings.HasSuffix(out, strings.Repeat("a", maxRenderEventValueLen)) {
		t.Fatalf("expected value truncated to exactly %d bytes without ellipsis, got %q", maxRenderEventValueLen, out)
	}
	if len(out) > maxRenderEventValueLen+64 {
		t.Fatalf("rendered event line too long: %d", len(out))
	}
}
