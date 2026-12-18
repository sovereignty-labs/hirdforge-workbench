package agent

import (
	"sort"
	"strings"
	"sync"
)

// TrackedTask is the per-session PR/issue bookkeeping the loop maintains while
// a task runs. Moved from cmd/agent's TrackedTask, unmodified.
type TrackedTask struct {
	IssueNumber  int
	IssueOwner   string
	IssueRepo    string
	PRCreated    bool
	PRUrl        string
	ToolRetries  int
	FilesWritten []string
	BranchName   string
}

// SessionSummary is one row of the /sessions listing.
type SessionSummary struct {
	SessionID string
	Messages  int
}

// SessionStore is the concurrency-critical session state the Message loop
// reads and writes under a single mutex. The maps and mutex were cmd/agent's
// package globals (sessions, seenSessions, sessionContextMemoryIDs,
// sessionValidatedIDs, episodicStates, trackedTasks, sessionsMu); every method
// below is the original lock block moved verbatim so the loop's concurrency
// semantics are unchanged. The shell (cmd/agent today, the workbench server
// later) owns one instance and hands it to the loop through Deps.Store; the
// HTTP routes share the same instance.
type SessionStore struct {
	mu               sync.Mutex
	sessions         map[string][]Message
	seenSessions     map[string]bool
	contextMemoryIDs map[string]map[string]struct{}
	validatedIDs     map[string]map[string]bool
	episodicStates   map[string]string // sessionID -> loaded narrative
	trackedTasks     map[string]*TrackedTask
}

func NewSessionStore() *SessionStore {
	return &SessionStore{
		sessions:         map[string][]Message{},
		seenSessions:     map[string]bool{},
		contextMemoryIDs: map[string]map[string]struct{}{},
		validatedIDs:     map[string]map[string]bool{},
		episodicStates:   map[string]string{},
		trackedTasks:     map[string]*TrackedTask{},
	}
}

// FirstHistory returns the session's history copy and whether this is the
// session's first Message, marking it seen. (was the sessions/seenSessions
// lock block at the top of the loop)
func (s *SessionStore) FirstHistory(sessionID string) (history []Message, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history = append([]Message(nil), s.sessions[sessionID]...)
	first = !s.seenSessions[sessionID]
	if first {
		s.seenSessions[sessionID] = true
	}
	return history, first
}

// History returns a copy of the session's stored messages.
func (s *SessionStore) History(sessionID string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.sessions[sessionID]...)
}

// AppendHistory appends messages to the session's stored history.
func (s *SessionStore) AppendHistory(sessionID string, msgs ...Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sessionID] = append(s.sessions[sessionID], msgs...)
}

// SetEpisodic records the loaded episodic narrative for the session.
func (s *SessionStore) SetEpisodic(sessionID, narrative string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.episodicStates[sessionID] = narrative
}

// Episodic returns the session's loaded episodic narrative ("" if none).
func (s *SessionStore) Episodic(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.episodicStates[sessionID]
}

// TakeTrackedTask returns a copy of the session's tracked task and removes the
// entry. (was the defer block that snapshots trackedTasks before the DLQ
// goroutine reads it)
func (s *SessionStore) TakeTrackedTask(sessionID string) *TrackedTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	ttPtr := s.trackedTasks[sessionID]
	if ttPtr == nil {
		return nil
	}
	tt := *ttPtr
	tt.FilesWritten = append([]string(nil), ttPtr.FilesWritten...)
	delete(s.trackedTasks, sessionID)
	return &tt
}

// IncToolRetries bumps the session's tool-retry counter if tracking exists.
func (s *SessionStore) IncToolRetries(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trackedTasks[sessionID] != nil {
		s.trackedTasks[sessionID].ToolRetries++
	}
}

// AppendFileWritten records a file the loop wrote, if tracking exists.
func (s *SessionStore) AppendFileWritten(sessionID, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trackedTasks[sessionID] != nil {
		s.trackedTasks[sessionID].FilesWritten = append(s.trackedTasks[sessionID].FilesWritten, path)
	}
}

// MarkPRCreated records the created PR on the session's tracked task and
// returns the issue coordinates captured with it.
func (s *SessionStore) MarkPRCreated(sessionID, prURL, branch string) (issueOwner, issueRepo string, issueNum int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trackedTasks[sessionID] != nil {
		s.trackedTasks[sessionID].PRCreated = true
		s.trackedTasks[sessionID].PRUrl = prURL
		s.trackedTasks[sessionID].BranchName = branch
		issueOwner = s.trackedTasks[sessionID].IssueOwner
		issueRepo = s.trackedTasks[sessionID].IssueRepo
		issueNum = s.trackedTasks[sessionID].IssueNumber
	}
	return issueOwner, issueRepo, issueNum
}

// SetIssue records the detected issue on the session's tracked task, creating
// the entry if needed.
func (s *SessionStore) SetIssue(sessionID string, issueIdx int, owner, repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trackedTasks[sessionID] == nil {
		s.trackedTasks[sessionID] = &TrackedTask{}
	}
	s.trackedTasks[sessionID].IssueNumber = issueIdx
	s.trackedTasks[sessionID].IssueOwner = owner
	s.trackedTasks[sessionID].IssueRepo = repo
}

// TrackedTask returns the live tracked-task pointer for the session (nil if
// none). (was the direct map read in the task-completion path)
func (s *SessionStore) TrackedTask(sessionID string) *TrackedTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trackedTasks[sessionID]
}

// DeleteSession removes every per-session record (the DELETE /sessions block);
// the episodic narrative is purged only when the shell runs with episodic on.
func (s *SessionStore) DeleteSession(sessionID string, purgeEpisodic bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
	delete(s.seenSessions, sessionID)
	delete(s.contextMemoryIDs, sessionID)
	delete(s.validatedIDs, sessionID)
	if purgeEpisodic {
		delete(s.episodicStates, sessionID)
	}
	delete(s.trackedTasks, sessionID)
}

// ListSessions returns the sorted per-session Message counts (the GET
// /sessions block).
func (s *SessionStore) ListSessions() []SessionSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]SessionSummary, 0, len(ids))
	for _, id := range ids {
		out = append(out, SessionSummary{SessionID: id, Messages: len(s.sessions[id])})
	}
	return out
}

// AddContextMemoryIDs merges the given memory ids into the session's context
// set. (was addSessionContextMemoryIDs)
func (s *SessionStore) AddContextMemoryIDs(sessionID string, ids []string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.contextMemoryIDs[sessionID]
	if !ok {
		set = map[string]struct{}{}
		s.contextMemoryIDs[sessionID] = set
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		set[id] = struct{}{}
	}
}

// ContextMemoryIDs returns the sorted ids in the session's context set. (was
// snapshotSessionContextMemoryIDs)
func (s *SessionStore) ContextMemoryIDs(sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.contextMemoryIDs[sessionID]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// MarkMemoryValidated records a memory id as validated for the session and
// reports whether it was newly validated. (was markSessionMemoryValidated)
func (s *SessionStore) MarkMemoryValidated(sessionID, memoryID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	memoryID = strings.TrimSpace(memoryID)
	if sessionID == "" || memoryID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	set, ok := s.validatedIDs[sessionID]
	if !ok {
		set = map[string]bool{}
		s.validatedIDs[sessionID] = set
	}
	if set[memoryID] {
		return false
	}
	set[memoryID] = true
	return true
}
