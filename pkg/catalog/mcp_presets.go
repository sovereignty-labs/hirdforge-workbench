package catalog

import (
	"fmt"
	"strings"
)

// MCP server categories.
const (
	// MCPCategoryVCS: source forges and code hosting.
	MCPCategoryVCS = "vcs"
	// MCPCategoryPM: project and issue tracking.
	MCPCategoryPM = "project-management"
	// MCPCategoryObservability: error tracking and monitoring.
	MCPCategoryObservability = "observability"
	// MCPCategoryChat: team chat.
	MCPCategoryChat = "chat"
	// MCPCategoryData: databases and cloud platforms.
	MCPCategoryData = "data"
	// MCPCategoryProductivity: docs, workspace, and browser tooling.
	MCPCategoryProductivity = "productivity"
	// MCPCategoryLocal: runs against the local machine.
	MCPCategoryLocal = "local"
)

// MCPEnvVar is one environment variable a preset needs before it can run.
type MCPEnvVar struct {
	Name string `json:"name"`
	// Description tells the operator what the value is.
	Description string `json:"description"`
	// Secret reports whether the value is a credential (handle it as one:
	// never log it, store it in the secret store).
	Secret bool `json:"secret"`
}

// MCPServerPreset is a 1-click definition for a popular MCP server: the
// command line to launch it plus the environment it needs. BuildConfig turns
// operator-supplied env values into a validated, launch-ready command.
type MCPServerPreset struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Category    string `json:"category"`
	// Command is the executable (npx -y, uvx, docker, or a binary name).
	Command string   `json:"command"`
	Args    []string `json:"args"`
	// RequiredEnv lists the environment variables the server needs, in the
	// order the setup UI should ask for them.
	RequiredEnv []MCPEnvVar `json:"required_env"`
	DocsURL     string      `json:"docs_url"`
}

// mcpPresets is the catalog, ordered as the UI shows it.
var mcpPresets = []MCPServerPreset{
	{
		ID:          "github",
		Name:        "GitHub",
		Description: "Repositories, issues, pull requests, and search via the GitHub MCP server.",
		Category:    MCPCategoryVCS,
		Command:     "docker",
		Args:        []string{"run", "-i", "--rm", "-e", "GITHUB_PERSONAL_ACCESS_TOKEN", "mcp/github"},
		RequiredEnv: []MCPEnvVar{
			{Name: "GITHUB_PERSONAL_ACCESS_TOKEN", Description: "GitHub personal access token (repo scope)", Secret: true},
		},
		DocsURL: "https://github.com/github/github-mcp-server",
	},
	{
		ID:          "gitlab",
		Name:        "GitLab",
		Description: "Projects, issues, and merge requests via the GitLab MCP server.",
		Category:    MCPCategoryVCS,
		Command:     "npx",
		Args:        []string{"-y", "@modelcontextprotocol/server-gitlab"},
		RequiredEnv: []MCPEnvVar{
			{Name: "GITLAB_PERSONAL_ACCESS_TOKEN", Description: "GitLab personal access token (api scope)", Secret: true},
			{Name: "GITLAB_API_URL", Description: "GitLab instance URL (https://gitlab.com/api/v4 for gitlab.com)", Secret: false},
		},
		DocsURL: "https://github.com/modelcontextprotocol/servers/tree/main/src/gitlab",
	},
	{
		ID:          "linear",
		Name:        "Linear",
		Description: "Issues, projects, and cycles via the official Linear MCP server.",
		Category:    MCPCategoryPM,
		Command:     "npx",
		Args:        []string{"-y", "linear-mcp-server"},
		RequiredEnv: []MCPEnvVar{
			{Name: "LINEAR_API_KEY", Description: "Linear personal API key", Secret: true},
		},
		DocsURL: "https://linear.app/docs/api",
	},
	{
		ID:          "sentry",
		Name:        "Sentry",
		Description: "Issues, events, and releases via the hosted Sentry MCP server.",
		Category:    MCPCategoryObservability,
		Command:     "npx",
		Args:        []string{"-y", "mcp-remote", "https://mcp.sentry.dev/mcp"},
		RequiredEnv: []MCPEnvVar{
			{Name: "SENTRY_AUTH_TOKEN", Description: "Sentry auth token (org:read scope)", Secret: true},
		},
		DocsURL: "https://docs.sentry.dev/product/mcp/",
	},
	{
		ID:          "slack",
		Name:        "Slack",
		Description: "Channels, messages, and canvas access via the Slack MCP server.",
		Category:    MCPCategoryChat,
		Command:     "npx",
		Args:        []string{"-y", "@modelcontextprotocol/server-slack"},
		RequiredEnv: []MCPEnvVar{
			{Name: "SLACK_BOT_TOKEN", Description: "Slack bot token (xoxb-...)", Secret: true},
			{Name: "SLACK_TEAM_ID", Description: "Slack workspace/team ID", Secret: false},
		},
		DocsURL: "https://github.com/modelcontextprotocol/servers/tree/main/src/slack",
	},
	{
		ID:          "postgres",
		Name:        "PostgreSQL",
		Description: "Read-only SQL access to a PostgreSQL database.",
		Category:    MCPCategoryData,
		Command:     "npx",
		Args:        []string{"-y", "@modelcontextprotocol/server-postgres"},
		RequiredEnv: []MCPEnvVar{
			{Name: "POSTGRES_CONNECTION_STRING", Description: "PostgreSQL connection URL (postgresql://user:pass@host:5432/db)", Secret: true},
		},
		DocsURL: "https://github.com/modelcontextprotocol/servers/tree/main/src/postgres",
	},
	{
		ID:          "aws",
		Name:        "AWS",
		Description: "AWS account operations via the official AWS MCP server.",
		Category:    MCPCategoryData,
		Command:     "uvx",
		Args:        []string{"mcp-server-aws"},
		RequiredEnv: []MCPEnvVar{
			{Name: "AWS_ACCESS_KEY_ID", Description: "AWS access key ID", Secret: true},
			{Name: "AWS_SECRET_ACCESS_KEY", Description: "AWS secret access key", Secret: true},
			{Name: "AWS_DEFAULT_REGION", Description: "Default AWS region (e.g. us-east-1)", Secret: false},
		},
		DocsURL: "https://github.com/awslabs/mcp-server-aws",
	},
	{
		ID:          "google-workspace",
		Name:        "Google Workspace",
		Description: "Gmail, Calendar, and Drive access via the Workspace MCP server.",
		Category:    MCPCategoryProductivity,
		Command:     "npx",
		Args:        []string{"-y", "@modelcontextprotocol/server-gdrive"},
		RequiredEnv: []MCPEnvVar{
			{Name: "GOOGLE_CLIENT_ID", Description: "OAuth client ID", Secret: false},
			{Name: "GOOGLE_CLIENT_SECRET", Description: "OAuth client secret", Secret: true},
			{Name: "GOOGLE_REFRESH_TOKEN", Description: "OAuth refresh token for the Workspace account", Secret: true},
		},
		DocsURL: "https://github.com/modelcontextprotocol/servers/tree/main/src/gdrive",
	},
	{
		ID:          "notion",
		Name:        "Notion",
		Description: "Pages, databases, and search via the official Notion MCP server.",
		Category:    MCPCategoryProductivity,
		Command:     "npx",
		Args:        []string{"-y", "@notionhq/notion-mcp-server"},
		RequiredEnv: []MCPEnvVar{
			{Name: "NOTION_API_KEY", Description: "Notion integration secret", Secret: true},
		},
		DocsURL: "https://developers.notion.com/docs/get-started-with-model-context-protocol-mcp",
	},
	{
		ID:          "playwright",
		Name:        "Playwright",
		Description: "Browser automation and page inspection via the Playwright MCP server.",
		Category:    MCPCategoryProductivity,
		Command:     "npx",
		Args:        []string{"-y", "@playwright/mcp@latest"},
		RequiredEnv: nil,
		DocsURL:     "https://github.com/microsoft/playwright-mcp",
	},
	{
		ID:          "filesystem",
		Name:        "Filesystem",
		Description: "File read/write confined to directories the operator grants.",
		Category:    MCPCategoryLocal,
		Command:     "npx",
		Args:        []string{"-y", "@modelcontextprotocol/server-filesystem"},
		RequiredEnv: []MCPEnvVar{
			{Name: "FILESYSTEM_ALLOWED_DIR", Description: "Absolute directory the server may access (passed as its first argument)", Secret: false},
		},
		DocsURL: "https://github.com/modelcontextprotocol/servers/tree/main/src/filesystem",
	},
}

// MCPServerPresets returns the whole catalog in display order.
func MCPServerPresets() []MCPServerPreset {
	out := make([]MCPServerPreset, len(mcpPresets))
	copy(out, mcpPresets)
	return out
}

// LookupMCPServerPreset finds a preset by ID. ok is false when no preset has
// it.
func LookupMCPServerPreset(id string) (MCPServerPreset, bool) {
	for _, p := range mcpPresets {
		if p.ID == id {
			return p, true
		}
	}
	return MCPServerPreset{}, false
}

// MCPServerConfig is the launch-ready command a validated env map produces.
type MCPServerConfig struct {
	// Command is the preset's executable.
	Command string
	// Args is the preset's argument list, with any env-derived arguments
	// (filesystem roots) appended.
	Args []string
	// Env maps the preset's required variable names to their validated
	// values. Keys the preset does not declare are rejected, so a stray
	// variable can never ride along.
	Env map[string]string
}

// shellMetachars are the characters a value must not contain: the command is
// executed directly (no shell), and a value that carries them is almost
// certainly an injection attempt or a copy-paste mistake rather than a real
// credential, URL, or path.
const shellMetachars = ";|&$`><\n\r\"'\\"

// BuildConfig validates an operator-supplied env map against the preset's
// required variables and returns the launch-ready config. Every required
// variable must be present and non-empty; values must not contain shell
// metacharacters or control bytes. Keys outside the preset's set are
// rejected. On failure it returns which variables are missing and which
// values are invalid, never echoing a secret value back.
func (p MCPServerPreset) BuildConfig(env map[string]string) (MCPServerConfig, error) {
	required := map[string]MCPEnvVar{}
	for _, v := range p.RequiredEnv {
		required[v.Name] = v
	}
	// filesystem takes its allowed directory as an argument, not an env var.
	argVars := map[string]bool{}
	if p.ID == "filesystem" {
		argVars["FILESYSTEM_ALLOWED_DIR"] = true
	}

	var missing, invalid, unknown []string
	out := make(map[string]string, len(env))
	for name, val := range env {
		if _, ok := required[name]; !ok {
			unknown = append(unknown, name)
			continue
		}
		if strings.TrimSpace(val) == "" {
			invalid = append(invalid, name+" (empty)")
			out[name] = val // keep it out of "missing"; it was supplied
			continue
		}
		if err := checkEnvValue(val); err != nil {
			invalid = append(invalid, name+" ("+err.Error()+")")
			continue
		}
		out[name] = val
	}
	for _, v := range p.RequiredEnv {
		if argVars[v.Name] {
			continue // satisfied as an argument below
		}
		if _, ok := out[v.Name]; !ok {
			missing = append(missing, v.Name)
		}
	}
	switch {
	case len(missing) > 0:
		return MCPServerConfig{}, fmt.Errorf("mcp preset %s: missing required env: %s", p.ID, strings.Join(missing, ", "))
	case len(unknown) > 0:
		return MCPServerConfig{}, fmt.Errorf("mcp preset %s: unknown env keys: %s", p.ID, strings.Join(sortedCopy(unknown), ", "))
	case len(invalid) > 0:
		return MCPServerConfig{}, fmt.Errorf("mcp preset %s: invalid env values (empty or shell metacharacters): %s", p.ID, strings.Join(sortedCopy(invalid), ", "))
	}

	args := append([]string{}, p.Args...)
	if root, ok := out["FILESYSTEM_ALLOWED_DIR"]; ok {
		args = append(args, root)
	}
	return MCPServerConfig{Command: p.Command, Args: args, Env: out}, nil
}

// checkEnvValue rejects empty values and shell metacharacters and control
// characters. The command is executed directly without a shell, so the
// metacharacter rule is defense in depth against a value that was meant for
// a shell snippet rather than for this process.
func checkEnvValue(val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("empty")
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("control character")
		}
		if strings.IndexByte(shellMetachars, c) >= 0 {
			return fmt.Errorf("shell metacharacter %q", string(c))
		}
	}
	return nil
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
