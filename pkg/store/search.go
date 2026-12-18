package store

import (
	"database/sql"
	"sort"
	"strings"
)

// ThreadSearchOptions configures cross-thread full-text search (D49, P19).
type ThreadSearchOptions struct {
	Query            string
	ProjectID        string
	IncludeArchived  bool
	IncludeSubagents bool
	Limit            int
}

// ThreadSearchHit is one ranked match across thread titles, branches, and messages.
type ThreadSearchHit struct {
	ThreadID    string  `json:"thread_id"`
	ProjectID   string  `json:"project_id"`
	ThreadTitle string  `json:"thread_title"`
	Branch      string  `json:"branch"`
	Archived    bool    `json:"archived"`
	MatchKind   string  `json:"match_kind"` // title | message
	MessageID   *string `json:"message_id,omitempty"`
	Role        string  `json:"role,omitempty"`
	Snippet     string  `json:"snippet"`
	CreatedAt   string  `json:"created_at"`
	MatchCount  int     `json:"match_count"`
}

// SearchThreads performs case-insensitive tokenized full-text search across
// thread titles, branches, and durable message text. Multi-term queries require
// every whitespace-separated term to appear in the matched title/branch or
// message text, ranking title/exact-phrase matches highest and then recency.
func (d *DB) SearchThreads(opts ThreadSearchOptions) []ThreadSearchHit {
	rawQ := strings.TrimSpace(opts.Query)
	if rawQ == "" {
		return []ThreadSearchHit{}
	}
	terms := strings.Fields(strings.ToLower(rawQ))
	if len(terms) == 0 {
		return []ThreadSearchHit{}
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}

	type scored struct {
		hit   ThreadSearchHit
		score int
	}
	byThread := map[string]*scored{}

	// 1. Search thread titles & branches.
	var where []string
	var args []any
	if opts.ProjectID != "" {
		where = append(where, `t.project_id = ?`)
		args = append(args, opts.ProjectID)
	}
	if !opts.IncludeArchived {
		where = append(where, `t.archived_at IS NULL`)
	}
	if !opts.IncludeSubagents {
		where = append(where, `t.parent_thread_id IS NULL`)
	}
	for _, term := range terms {
		where = append(where, `(LOWER(t.title) LIKE ? ESCAPE '\' OR LOWER(t.branch) LIKE ? ESCAPE '\')`)
		like := "%" + escapeLike(term) + "%"
		args = append(args, like, like)
	}
	titleSQL := `SELECT t.id, t.project_id, t.title, t.branch, t.archived_at, t.created_at FROM threads t`
	if len(where) > 0 {
		titleSQL += ` WHERE ` + strings.Join(where, ` AND `)
	}
	titleSQL += ` ORDER BY t.created_at DESC LIMIT ?`
	args = append(args, limit*2)

	rows, err := d.db.Query(titleSQL, args...)
	if err != nil {
		panic(Fault{Op: "search thread titles", Err: err})
	}
	lowerPhrase := strings.ToLower(rawQ)
	for rows.Next() {
		var tid, pid, title, branch, createdAt string
		var archived sql.NullString
		if err := rows.Scan(&tid, &pid, &title, &branch, &archived, &createdAt); err != nil {
			_ = rows.Close()
			panic(Fault{Op: "search thread titles scan", Err: err})
		}
		sc := 100
		if strings.Contains(strings.ToLower(title), lowerPhrase) {
			sc += 50
		}
		byThread[tid] = &scored{
			score: sc,
			hit: ThreadSearchHit{
				ThreadID:    tid,
				ProjectID:   pid,
				ThreadTitle: title,
				Branch:      branch,
				Archived:    archived.Valid,
				MatchKind:   "title",
				Snippet:     title,
				CreatedAt:   createdAt,
				MatchCount:  1,
			},
		}
	}
	_ = rows.Close()

	// 2. Search durable message text across matching threads.
	var mWhere []string
	var mArgs []any
	if opts.ProjectID != "" {
		mWhere = append(mWhere, `t.project_id = ?`)
		mArgs = append(mArgs, opts.ProjectID)
	}
	if !opts.IncludeArchived {
		mWhere = append(mWhere, `t.archived_at IS NULL`)
	}
	if !opts.IncludeSubagents {
		mWhere = append(mWhere, `t.parent_thread_id IS NULL`)
	}
	for _, term := range terms {
		mWhere = append(mWhere, `LOWER(m.text) LIKE ? ESCAPE '\'`)
		mArgs = append(mArgs, "%"+escapeLike(term)+"%")
	}
	msgSQL := `SELECT m.id, m.thread_id, t.project_id, t.title, t.branch, t.archived_at, m.role, m.text, m.created_at
FROM messages m
JOIN threads t ON t.id = m.thread_id
WHERE ` + strings.Join(mWhere, ` AND `) + `
ORDER BY m.created_at DESC
LIMIT ?`
	mArgs = append(mArgs, limit*6)

	mRows, err := d.db.Query(msgSQL, mArgs...)
	if err != nil {
		panic(Fault{Op: "search messages", Err: err})
	}
	for mRows.Next() {
		var mid, tid, pid, title, branch, role, text, createdAt string
		var archived sql.NullString
		if err := mRows.Scan(&mid, &tid, &pid, &title, &branch, &archived, &role, &text, &createdAt); err != nil {
			_ = mRows.Close()
			panic(Fault{Op: "search messages scan", Err: err})
		}
		sc := 60
		if strings.Contains(strings.ToLower(text), lowerPhrase) {
			sc += 25
		}
		if cur, ok := byThread[tid]; ok {
			cur.hit.MatchCount++
			cur.score += 5
			// If the existing entry was a title-only hit, keep title score boost
			// but enrich snippet with the matching message excerpt for context!
			if cur.hit.MessageID == nil {
				midCopy := mid
				cur.hit.MessageID = &midCopy
				cur.hit.Role = role
				cur.hit.Snippet = extractSnippet(text, terms[0], 180)
				if createdAt > cur.hit.CreatedAt {
					cur.hit.CreatedAt = createdAt
				}
			}
			continue
		}
		midCopy := mid
		byThread[tid] = &scored{
			score: sc,
			hit: ThreadSearchHit{
				ThreadID:    tid,
				ProjectID:   pid,
				ThreadTitle: title,
				Branch:      branch,
				Archived:    archived.Valid,
				MatchKind:   "message",
				MessageID:   &midCopy,
				Role:        role,
				Snippet:     extractSnippet(text, terms[0], 180),
				CreatedAt:   createdAt,
				MatchCount:  1,
			},
		}
	}
	_ = mRows.Close()

	all := make([]*scored, 0, len(byThread))
	for _, s := range byThread {
		all = append(all, s)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		if all[i].hit.CreatedAt != all[j].hit.CreatedAt {
			return all[i].hit.CreatedAt > all[j].hit.CreatedAt
		}
		return all[i].hit.ThreadID < all[j].hit.ThreadID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]ThreadSearchHit, len(all))
	for i, s := range all {
		out[i] = s.hit
	}
	return out
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func extractSnippet(text, term string, maxLen int) string {
	clean := strings.Join(strings.Fields(text), " ")
	if len(clean) <= maxLen {
		return clean
	}
	lower := strings.ToLower(clean)
	idx := strings.Index(lower, term)
	if idx < 0 {
		return clean[:maxLen-1] + "…"
	}
	start := idx - maxLen/3
	if start < 0 {
		start = 0
	}
	end := start + maxLen
	if end > len(clean) {
		end = len(clean)
		start = end - maxLen
		if start < 0 {
			start = 0
		}
	}
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(clean) {
		suffix = "…"
	}
	return prefix + strings.TrimSpace(clean[start:end]) + suffix
}
