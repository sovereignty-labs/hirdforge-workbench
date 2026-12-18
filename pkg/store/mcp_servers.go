// Package store — the Phase 9 MCP server objects (Task 9.9 schema, Task
// 9.9 accessors): mcp_servers. An MCP server is operator-configured tool
// plumbing: a name, a transport (http = a JSON-RPC endpoint URL, stdio = a
// command line to launch), and the allow_unmanaged flag (this server's tools
// are free in unmanaged mode only — never free in standard/managed).
//
// These accessors are on *DB (not the Store interface): the server programs
// against *DB directly, and the in-memory reference store does not host MCP
// servers. No secrets in this table (v1 has no auth-header field; a server
// that needs auth bakes it into the URL or command — the operator's choice).
package store

import (
	"database/sql"
)

// McpServer is an operator-configured MCP server (Task 9.9 schema).
// Transport is "http" or "stdio"; URL is set for http, Command for stdio
// (the API enforces the pairing; the DB does not). AllowUnmanaged is the
// policy allowlist flag: when true, this server's tools classify free in
// unmanaged mode and held everywhere else; when false, held in every mode.
type McpServer struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Transport      string  `json:"transport"`
	URL            *string `json:"url"`
	Command        *string `json:"command"`
	AllowUnmanaged bool    `json:"allow_unmanaged"`
	CreatedAt      string  `json:"created_at"`
	ArchivedAt     *string `json:"archived_at"`
}

const mcpServerCols = `id, name, transport, url, command, allow_unmanaged, created_at, archived_at`

func scanMcpServer(sc interface{ Scan(...any) error }) (McpServer, error) {
	var s McpServer
	var url, command, archived sql.NullString
	var allow int
	if err := sc.Scan(&s.ID, &s.Name, &s.Transport, &url, &command, &allow, &s.CreatedAt, &archived); err != nil {
		return McpServer{}, err
	}
	if url.Valid {
		v := url.String
		s.URL = &v
	}
	if command.Valid {
		v := command.String
		s.Command = &v
	}
	s.AllowUnmanaged = allow != 0
	if archived.Valid {
		v := archived.String
		s.ArchivedAt = &v
	}
	return s, nil
}

// CreateMcpServer mints a server id (mc_<seq>_<hex8>) and records the row.
// The caller validates the transport/url/command pairing (the API layer);
// the store stores what it is given.
func (d *DB) CreateMcpServer(s McpServer) (McpServer, error) {
	id, err := d.nextID("mc")
	if err != nil {
		return McpServer{}, err
	}
	s.ID = id
	s.CreatedAt = now()
	_, err = d.db.Exec(`INSERT INTO mcp_servers(id,name,transport,url,command,allow_unmanaged,created_at,archived_at) VALUES(?,?,?,?,?,?,?,?)`,
		s.ID, s.Name, s.Transport, nullStr(s.URL), nullStr(s.Command), boolInt(s.AllowUnmanaged), s.CreatedAt, nullStr(s.ArchivedAt))
	if err != nil {
		return McpServer{}, Fault{Op: "create mcp server", Err: err}
	}
	return s, nil
}

// ListMcpServers returns the live servers (archived excluded), stored order.
func (d *DB) ListMcpServers() []McpServer {
	rows, err := d.db.Query(`SELECT ` + mcpServerCols + ` FROM mcp_servers WHERE archived_at IS NULL ORDER BY created_at, id`)
	if err != nil {
		panic(Fault{Op: "list mcp servers", Err: err})
	}
	defer rows.Close()
	out := []McpServer{}
	for rows.Next() {
		s, err := scanMcpServer(rows)
		if err != nil {
			panic(Fault{Op: "list mcp servers", Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list mcp servers", Err: err})
	}
	return out
}

func (d *DB) GetMcpServer(id string) (McpServer, bool) {
	row := d.db.QueryRow(`SELECT `+mcpServerCols+` FROM mcp_servers WHERE id=?`, id)
	s, err := scanMcpServer(row)
	if err == sql.ErrNoRows {
		return McpServer{}, false
	}
	if err != nil {
		panic(Fault{Op: "get mcp server " + id, Err: err})
	}
	return s, true
}

// UpdateMcpServer writes the full row (the API layer merges the PATCH's
// pointer fields onto the stored row before calling).
func (d *DB) UpdateMcpServer(s McpServer) error {
	res, err := d.db.Exec(`UPDATE mcp_servers SET name=?, transport=?, url=?, command=?, allow_unmanaged=? WHERE id=?`,
		s.Name, s.Transport, nullStr(s.URL), nullStr(s.Command), boolInt(s.AllowUnmanaged), s.ID)
	if err != nil {
		return Fault{Op: "update mcp server " + s.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("mcp server " + s.ID)
	}
	return nil
}

// ArchiveMcpServer soft-archives the row (409 semantics: already-archived is
// a Conflict, not a silent no-op).
func (d *DB) ArchiveMcpServer(id string) error {
	s, ok := d.GetMcpServer(id)
	if !ok {
		return NotFound("mcp server " + id)
	}
	if s.ArchivedAt != nil {
		return Conflict("mcp server " + id + " is already archived")
	}
	if _, err := d.db.Exec(`UPDATE mcp_servers SET archived_at=? WHERE id=?`, now(), id); err != nil {
		return Fault{Op: "archive mcp server " + id, Err: err}
	}
	return nil
}
