package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// The resource types and the Store seam live in pkg/store (Phase 4, Task
// 4.1): the SQLite store is the server's store, and these aliases keep every
// existing reference (handlers, tests, the in-memory reference implementation
// below) source-identical. The swap is the only call-site change
// (PHASE4_EXECUTION_SPEC_v1.md, Task 4.1).
type (
	Project         = storepkg.Project
	Thread          = storepkg.Thread
	SessionSummary  = storepkg.SessionSummary
	Session         = storepkg.Session
	Store           = storepkg.Store
	DecisionRecord  = storepkg.DecisionRecord
	DecisionOutcome = storepkg.DecisionOutcome
)

// memStore is the Phase 2 Store: mutex-guarded in-memory maps, resources
// ordered by creation. IDs are opaque and server-generated (p_<n>_<hex>,
// t_<n>_<hex>, s_<n>_<hex>). The 4-byte crypto/rand suffix makes ids unique
// ACROSS server runs, not just within one: the worktree/branch layout
// derives from the ids (wb/<pID>/<tID>, <dataDir>/worktrees/<pID>/<tID>),
// and a restart reusing a prior run's ids would collide with the orphan
// worktrees the scan leaves on disk (D39 amendment to approved design A).
type memStore struct {
	mu        sync.Mutex
	seq       int
	projects  map[string]Project
	byPath    map[string]string // live (non-archived) path -> project id
	threads   map[string]Thread
	sessions  map[string]Session
	createdAt map[string]int // insertion order for lists
}

func NewMemStore() Store {
	return &memStore{
		projects:  map[string]Project{},
		byPath:    map[string]string{},
		threads:   map[string]Thread{},
		sessions:  map[string]Session{},
		createdAt: map[string]int{},
	}
}

func (s *memStore) CreateProject(p Project) (Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, live := s.byPath[p.Path]; live {
		return Project{}, errConflict("a project is already open at " + p.Path)
	}
	s.seq++
	id, err := nextID("p", s.seq)
	if err != nil {
		return Project{}, err
	}
	p.ID = id
	p.CreatedAt = nowRFC3339()
	s.projects[p.ID] = p
	s.createdAt[p.ID] = s.seq
	s.byPath[p.Path] = p.ID
	return p, nil
}

// ListProjects mirrors pkg/store (Phase 9, Task 9.6): the rail's order is
// sort_key, then creation order. Pre-9.6 projects all carry sort_key 0, so
// they read in creation order exactly as before.
func (s *memStore) ListProjects() []Project {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Project, 0, len(s.projects))
	for _, p := range s.projects {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortKey != out[j].SortKey {
			return out[i].SortKey < out[j].SortKey
		}
		return s.createdAt[out[i].ID] < s.createdAt[out[j].ID]
	})
	return out
}

// UpdateProjectSortKey mirrors pkg/store (Phase 9, Task 9.6): the rail's
// drag-reorder key.
func (s *memStore) UpdateProjectSortKey(id string, key int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return errNotFound("project " + id)
	}
	p.SortKey = key
	s.projects[id] = p
	return nil
}

func (s *memStore) GetProject(id string) (Project, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	return p, ok
}

func (s *memStore) UpdateProject(id, name string, repoURL *string, defaultModel string) (Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return Project{}, errNotFound("project " + id)
	}
	p.Name = name
	p.RepoURL = repoURL
	p.DefaultModel = defaultModel
	s.projects[id] = p
	return p, nil
}

func (s *memStore) ArchiveProject(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return errNotFound("project " + id)
	}
	if p.ArchivedAt != nil {
		return errConflict("project " + id + " is already archived")
	}
	ts := nowRFC3339()
	p.ArchivedAt = &ts
	s.projects[id] = p
	delete(s.byPath, p.Path)
	return nil
}

func (s *memStore) CreateThread(th Thread) (Thread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.threads[th.ID]; exists {
		return Thread{}, errConflict("thread " + th.ID + " already exists")
	}
	s.seq++
	id, err := nextID("t", s.seq)
	if err != nil {
		return Thread{}, err
	}
	th.ID = id
	th.CreatedAt = nowRFC3339()
	s.threads[th.ID] = th
	s.createdAt[th.ID] = s.seq
	return th, nil
}

func (s *memStore) UpdateThread(th Thread) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[th.ID]; !ok {
		return errNotFound("thread " + th.ID)
	}
	s.threads[th.ID] = th
	return nil
}

func (s *memStore) UnarchiveProject(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[id]
	if !ok {
		return errNotFound("project " + id)
	}
	if p.ArchivedAt == nil {
		return errConflict("project " + id + " is not archived")
	}
	if _, live := s.byPath[p.Path]; live {
		return errConflict("a project is already open at " + p.Path)
	}
	p.ArchivedAt = nil
	s.projects[id] = p
	s.byPath[p.Path] = id
	return nil
}

// PurgeThread: the reference store keeps no turns or messages, so purging
// is deleting the row.
func (s *memStore) PurgeThread(id string) error {
	return s.DeleteThread(id)
}

func (s *memStore) DeleteThread(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.threads[id]; !ok {
		return errNotFound("thread " + id)
	}
	delete(s.threads, id)
	delete(s.createdAt, id)
	return nil
}

func (s *memStore) ListThreads(projectID string) []Thread {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Thread{}
	for _, th := range s.threads {
		if th.ProjectID == projectID {
			out = append(out, th)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return s.createdAt[out[i].ID] < s.createdAt[out[j].ID]
	})
	return out
}

func (s *memStore) GetThread(id string) (Thread, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	th, ok := s.threads[id]
	return th, ok
}

// ListChildThreads mirrors pkg/store (Phase 5, Task 5.2): the parent↔child
// link, queryable. memStore is the frozen Phase 2 reference — it carries
// the method so the seam stays whole, reading the same ParentThreadID the
// SQLite store persists.
func (s *memStore) ListChildThreads(parentThreadID string) []Thread {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Thread{}
	for _, th := range s.threads {
		if th.ParentThreadID != nil && *th.ParentThreadID == parentThreadID {
			out = append(out, th)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return s.createdAt[out[i].ID] < s.createdAt[out[j].ID]
	})
	return out
}

func (s *memStore) ArchiveThread(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	th, ok := s.threads[id]
	if !ok {
		return errNotFound("thread " + id)
	}
	if th.ArchivedAt != nil {
		return errConflict("thread " + id + " is already archived")
	}
	ts := nowRFC3339()
	th.ArchivedAt = &ts
	s.threads[id] = th
	return nil
}

func (s *memStore) UnarchiveThread(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	th, ok := s.threads[id]
	if !ok {
		return errNotFound("thread " + id)
	}
	if th.ArchivedAt == nil {
		return errConflict("thread " + id + " is not archived")
	}
	th.ArchivedAt = nil
	s.threads[id] = th
	return nil
}

// SetThreadSession updates the live-session summary embedded in the thread
// resource (contract: thread.session). A zero summary clears it.
func (s *memStore) SetThreadSession(threadID string, sum SessionSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	th, ok := s.threads[threadID]
	if !ok {
		return errNotFound("thread " + threadID)
	}
	if sum.ID == "" {
		th.Session = nil
	} else {
		th.Session = &sum
	}
	s.threads[threadID] = th
	return nil
}

func (s *memStore) CreateSession(ses Session) (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id, err := nextID("s", s.seq)
	if err != nil {
		return Session{}, err
	}
	ses.ID = id
	ses.StartedAt = nowRFC3339()
	s.sessions[ses.ID] = ses
	s.createdAt[ses.ID] = s.seq
	return ses, nil
}

func (s *memStore) ListSessions(threadID string) []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Session{}
	for _, ses := range s.sessions {
		if ses.ThreadID == threadID {
			out = append(out, ses)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return s.createdAt[out[i].ID] < s.createdAt[out[j].ID]
	})
	return out
}

func (s *memStore) GetSession(id string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[id]
	return ses, ok
}

// ListSessionsByStatus mirrors pkg/store (Phase 5, Task 5.3).
func (s *memStore) ListSessionsByStatus(status string) []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Session{}
	for _, ses := range s.sessions {
		if ses.Status == status {
			out = append(out, ses)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return s.createdAt[out[i].ID] < s.createdAt[out[j].ID]
	})
	return out
}

func (s *memStore) UpdateSession(ses Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[ses.ID]; !ok {
		return errNotFound("session " + ses.ID)
	}
	s.sessions[ses.ID] = ses
	return nil
}

// nextID builds one opaque id: <kind>_<seq>_<8 hex chars of crypto/rand>.
// Failure is loud: an id without its random component could collide across
// server runs (D39), so the create fails instead of proceeding.
func nextID(kind string, seq int) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errInternal("id generation failed: " + err.Error())
	}
	return fmt.Sprintf("%s_%d_%s", kind, seq, hex.EncodeToString(b[:])), nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }
