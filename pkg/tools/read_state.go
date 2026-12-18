package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
)

// M4 read-before-edit + staleness (BUILDER_HARNESS §M4).
//
// The benchmark refactor is a sequence of edits to the same file; the classic
// cascade is edit #2 targeting text that edit #1 just moved, so its old_str no
// longer matches and the run derails. The fix is to force fresh ground truth: an
// edit is only allowed against a file whose current content the agent has seen
// this session, and any change the agent has not seen invalidates that ground
// truth. But an edit or write the agent ITSELF performed established that new
// ground truth — re-reading an 8,600-line file between two consecutive self-
// edits is pure waste — so after a successful self-write the recorded hash is
// refreshed to the exact bytes written. External modifications (another process,
// a shell command, a sibling agent) still fail the check, because the disk bytes
// no longer equal any hash this session read or wrote.
//
// Keyed by scope, so it is opt-in: with no scope (many unit tests, non-session
// callers) enforcement is skipped and behavior is unchanged. The server sets
// each file tool's ReadScope to the THREAD id, so the record persists across
// turns of one thread (a per-turn session key forced a redundant read every
// turn — 326 avoidable failures over 7 days) and is dropped when the thread is
// archived or deleted.

type readStateStore struct {
	mu sync.Mutex
	// scope -> absPath -> content hash at the moment it was last read/written.
	hashes map[string]map[string]string
	// order tracks insertion order of scopes for bounded FIFO eviction (a
	// long-running server must not accumulate read state without limit).
	order []string
}

// maxReadStateScopes bounds the number of tracked scopes. Beyond it, the
// oldest-inserted scope is evicted FIFO so RAM stays strictly bounded.
const maxReadStateScopes = 2048

var sessionReads = &readStateStore{hashes: map[string]map[string]string{}}

func contentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readStateKey resolves the scope a record belongs under: the explicit scope
// when non-empty (thread-scoped server usage), otherwise the per-call
// _session_id argument (preserving 100% backwards compatibility with existing
// tests and non-server callers).
func readStateKey(scope string, args map[string]interface{}) string {
	if scope != "" {
		return scope
	}
	return stringifyArg(args, "_session_id")
}

// record notes that the agent now knows the current content of absPath (via a
// read or a write).
func (s *readStateStore) record(scope, absPath, hash string) {
	if scope == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.hashes[scope]; !exists {
		s.hashes[scope] = map[string]string{}
		s.order = append(s.order, scope)
	}
	s.hashes[scope][absPath] = hash
	for len(s.order) > maxReadStateScopes {
		evict := s.order[0]
		s.order = slices.Delete(s.order, 0, 1)
		delete(s.hashes, evict)
	}
}

// status reports whether absPath was read/written in this scope (known) and,
// if so, whether the on-disk content still matches what was known then
// (current).
func (s *readStateStore) status(scope, absPath, currentHash string) (known, current bool) {
	if scope == "" {
		return true, true // enforcement disabled without a scope
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hashes[scope][absPath]
	if !ok {
		return false, false
	}
	return true, h == currentHash
}

// ClearReadState drops all read tracking for a scope (called when a thread is
// archived or deleted so the store does not accumulate).
func ClearReadState(scope string) {
	if scope == "" {
		return
	}
	sessionReads.mu.Lock()
	defer sessionReads.mu.Unlock()
	delete(sessionReads.hashes, scope)
	for i, sc := range sessionReads.order {
		if sc == scope {
			sessionReads.order = slices.Delete(sessionReads.order, i, i+1)
			break
		}
	}
}

// scopeCount reports how many scopes are currently tracked (test seam for the
// bounded-eviction guarantee).
func (s *readStateStore) scopeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hashes)
}

// resetReadStateForTest clears everything (tests only).
func resetReadStateForTest() {
	sessionReads.mu.Lock()
	defer sessionReads.mu.Unlock()
	sessionReads.hashes = map[string]map[string]string{}
	sessionReads.order = nil
}
