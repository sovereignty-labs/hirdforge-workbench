package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

const (
	defaultHost = "127.0.0.1"
	defaultPort = "7777"

	envHost              = "HIRDFORGE_WORKBENCH_HOST"
	envPort              = "HIRDFORGE_WORKBENCH_PORT"
	envToken             = "HIRDFORGE_WORKBENCH_TOKEN"
	envDataDir           = "HIRDFORGE_WORKBENCH_DATA_DIR"
	envModels            = "HIRDFORGE_WORKBENCH_MODELS" // comma-separated allowed model names
	envDefaultModel      = "HIRDFORGE_WORKBENCH_MODEL"
	envInferURL          = "HIRDFORGE_WORKBENCH_INFERENCE_URL"
	envInferAPIKey       = "HIRDFORGE_WORKBENCH_INFERENCE_API_KEY"
	envGiteaToken        = "HIRDFORGE_WORKBENCH_GITEA_TOKEN"
	envTLSCert           = "HIRDFORGE_WORKBENCH_TLS_CERT"
	envTLSKey            = "HIRDFORGE_WORKBENCH_TLS_KEY"
	envPublicURL         = "HIRDFORGE_WORKBENCH_PUBLIC_URL"
	envKeyringKey        = "HIRDFORGE_WORKBENCH_KEYRING_KEY"
	envSandboxExtraPorts = "HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS"   // comma-separated TCP ports appended to the Landlock allowlist
	envBanner            = "HIRDFORGE_WORKBENCH_ENV_BANNER"            // optional environment banner (e.g. STAGING) served on /health
	envOpsdSocket        = "HIRDFORGE_WORKBENCH_OPSD_SOCKET"           // D57: workbench-opsd control socket; unset = elevated host_exec denied
	envMaxToolRounds     = "HIRDFORGE_WORKBENCH_MAX_TOOL_ROUNDS"       // native per-turn tool round cap (1..sessionMaxToolRoundsBound)
	envAllowPrivateNet   = "HIRDFORGE_WORKBENCH_ALLOW_PRIVATE_NETWORK" // explicit opt-out of the SSRF / browser private-network guards

	// Cloud STT/TTS voice support (Wave 1F). All optional: with every one of
	// them unset, the voice proxy behaves exactly as before (keyless local
	// Whisper/Kokoro/Speaches via HIRDFORGE_WORKBENCH_VOICE_URL).
	envVoiceSTTAPIKey   = "HIRDFORGE_WORKBENCH_VOICE_STT_API_KEY"
	envVoiceSTTModel    = "HIRDFORGE_WORKBENCH_VOICE_STT_MODEL"
	envVoiceTTSAPIKey   = "HIRDFORGE_WORKBENCH_VOICE_TTS_API_KEY"
	envVoiceTTSModel    = "HIRDFORGE_WORKBENCH_VOICE_TTS_MODEL"
	envVoiceTTSProvider = "HIRDFORGE_WORKBENCH_VOICE_TTS_PROVIDER"

	// Wave A2 (Track A2): multi-user auth, provider/MCP catalog, and the
	// exec sandbox backend. All optional: with every one unset the server
	// behaves exactly as before (single-token / loopback dev mode, host exec).
	envExecSandboxMode = "HIRDFORGE_WORKBENCH_EXEC_SANDBOX" // "host" (default) or "docker"
	envExecDockerImage = "HIRDFORGE_WORKBENCH_EXEC_DOCKER_IMAGE"

	// defaultExecDockerImage is the container the docker exec runner uses
	// when HIRDFORGE_WORKBENCH_EXEC_DOCKER_IMAGE is unset (Track A2).
	defaultExecDockerImage = "golang:1.24-bookworm"
	envSecretKey           = "HIRDFORGE_WORKBENCH_SECRET_KEY" // auth.SecretBox master (env; KWS_VAULT_KEY is the pkg/auth convention)
	envOIDCIssuer          = "HIRDFORGE_WORKBENCH_OIDC_ISSUER"
	envOIDCClientID        = "HIRDFORGE_WORKBENCH_OIDC_CLIENT_ID"
	envOIDCClientSecret    = "HIRDFORGE_WORKBENCH_OIDC_CLIENT_SECRET"
	envOIDCRedirectURL     = "HIRDFORGE_WORKBENCH_OIDC_REDIRECT_URL"
	envTrustProxyHeader    = "HIRDFORGE_WORKBENCH_TRUST_PROXY_HEADERS" // "1" enables Tailscale identity headers (auth.ParseTailscaleIdentity)
	envBrowseRoots         = "HIRDFORGE_WORKBENCH_BROWSE_ROOTS"        // optional path-list override of authorized local browse roots for /api/v1/paths/suggest
)

// Config is the resolved startup configuration for cmd/workbench-server.
// It reuses the v1 HIRDFORGE_WORKBENCH_* variables: same product, successor
// binary — the operator's existing env configures both lines identically.
// Models/DefaultModel configure the model list sessions may name (Task 2.3
// adds the inference endpoint/key to this same surface).
type Config struct {
	// OpsdSocket is the workbench-opsd control socket (D57). Empty means
	// elevated host_exec is denied loudly by policy; it is never ignored.
	OpsdSocket string

	Addr         string
	DataDir      string
	Token        string
	Models       []string
	DefaultModel string

	// Inference endpoint for hosted sessions (OpenAI-compatible
	// /v1/chat/completions). The API key is never logged (charter: never
	// expose or log secrets).
	InferenceURL    string
	InferenceAPIKey string

	// GiteaToken is the forge credential for pkg/scms (Phase 4, Task 4.4):
	// read once at startup, handed to the Forge constructor. Empty means
	// public repos only. It is never persisted (no column), never logged,
	// never placed in an event payload or error string — the design doc's
	// §6 boundary (docs/specs/PHASE4_SCMS_ADAPTER_DESIGN_v1.md).
	GiteaToken string
	// GiteaHost is the canonical forge host GiteaToken is for
	// (HIRDFORGE_WORKBENCH_GITEA_HOST). Required whenever the token is set.
	GiteaHost string

	// TLSCert/TLSKey are the operator-supplied cert/key files (Phase 6,
	// Task 6.2): both-or-neither, parsed at startup (a broken cert is a
	// refuse-to-start, never a plaintext fallback). Empty = plaintext,
	// exactly as before (loopback dev/tests/local mode). No
	// self-signed-by-default, no autocert in v1 — the operator brings a
	// cert (LAN or Tailscale-style).
	TLSCert string
	TLSKey  string

	// PublicURL is the optional externally reachable base URL of this server
	// (P13 D44 §7.4, HIRDFORGE_WORKBENCH_PUBLIC_URL), used to build full
	// webhookUrl values when creating webhook-triggered scheduled tasks.
	PublicURL string

	// KeyringKey is the optional master key (HIRDFORGE_WORKBENCH_KEYRING_KEY)
	// enabling the AES-256-GCM sealed file keychain at <dataDir>/secrets.sealed
	// for headless/Kubernetes pods without an OS Secret Service daemon. When
	// SecretKey is unset, initMultiUser also derives a domain-separated
	// auth.SecretBox key from KeyringKey so TOTP works with one master key.
	// Never logged or persisted in SQLite (D15).
	KeyringKey string

	// SandboxExtraPorts are additional TCP connect ports appended to the
	// Landlock sandbox allowlist for ACP harnesses, aligning Landlock with
	// operator-allowed peer ports (e.g., Kubernetes networkPolicy.allows).
	SandboxExtraPorts []uint16

	// EnvBanner is the optional environment banner (HIRDFORGE_WORKBENCH_ENV_BANNER,
	// e.g. "STAGING") served on /health when non-empty; the web shell renders
	// it as an amber top banner so a staging tab can never be mistaken for
	// prod. Unset (the prod default) renders nothing.
	EnvBanner string

	// Cloud voice credentials/models (Wave 1F). API keys are never logged,
	// never echoed in errors, and the ambient OPENAI_API_KEY fallback is only
	// ever honored when the configured voice URL targets api.openai.com — a
	// keyless local Whisper/Kokoro endpoint never receives any Authorization.
	VoiceSTTAPIKey   string
	VoiceSTTModel    string
	VoiceTTSAPIKey   string
	VoiceTTSModel    string
	VoiceTTSProvider string // "" or "openai" (default: Kokoro/Speaches/OpenAI/Groq-compatible) or "elevenlabs"

	// MaxToolRounds is the native tool loop's per-turn round cap
	// (HIRDFORGE_WORKBENCH_MAX_TOOL_ROUNDS, 1..500). Unset means
	// sessionMaxToolRounds. A turn that reaches it stops with the recorded
	// reason max_turns_reached, and the resolved value is what the UI shows
	// as the turn's MaxTurns badge and what /health reports.
	MaxToolRounds int

	// AllowPrivateNetwork is the operator's explicit opt-out (Wave 2 P1-1/P1-2
	// security fix) of the SSRF guards on http and browser-navigate: loopback,
	// link-local, and metadata destinations are blocked by default. Set it
	// only where sessions legitimately need to reach local/private endpoints
	// (e.g. a dev box pointing the tool at an httptest fixture or a local
	// preview). Unset (the prod default) keeps every guard on.
	AllowPrivateNetwork bool

	// --- Wave A2 (Track A2): multi-user auth, catalog, exec sandbox -----------

	// ExecSandboxMode selects the native exec backend: "host" (the default,
	// unchanged exec path) or "docker" (pkg/sandbox DockerRunner). Anything
	// else is a refuse-to-start.
	ExecSandboxMode string
	// ExecDockerImage is the container image the docker exec runner uses
	// (HIRDFORGE_WORKBENCH_EXEC_DOCKER_IMAGE). Unset = the Track A2 default
	// (golang:1.24-bookworm), applied by ResolveConfig.
	ExecDockerImage string
	// SecretKey is the auth.SecretBox master key (HIRDFORGE_WORKBENCH_SECRET_KEY):
	// TOTP secrets and per-user secrets are sealed with it, never stored as
	// plaintext. When KeyringKey is unset and SecretKey is at least 16
	// non-whitespace characters, newKeychain also derives a domain-separated
	// key for <dataDir>/secrets.sealed so endpoint/voice API keys work on
	// headless servers with a single master key. Empty means multi-user secret
	// features are disabled unless KeyringKey is set (the single-token mode is
	// unaffected).
	SecretKey string
	// OIDCIssuer/ClientID/ClientSecret/RedirectURL configure the optional
	// OpenID Connect Authorization Code + PKCE flow (auth/oidc.go). Empty
	// Issuer or ClientID disables /api/v1/auth/oidc/*. The client secret is
	// never logged or echoed.
	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCRedirectURL  string
	// TrustProxyHeaders (HIRDFORGE_WORKBENCH_TRUST_PROXY_HEADERS=1) is the
	// explicit opt-in for treating Tailscale identity headers as an identity
	// (auth.ParseTailscaleIdentity fails closed without it).
	TrustProxyHeaders bool
	// BrowseRoots optionally overrides the authorized local filesystem roots
	// for POST /api/v1/paths/suggest (HIRDFORGE_WORKBENCH_BROWSE_ROOTS,
	// filepath.ListSeparator-delimited absolute directories). Empty defaults to
	// $HOME plus existing non-archived local project parent directories.
	BrowseRoots []string
}

// ResolveConfig builds a Config from the optional -addr override (which wins
// over everything), the HIRDFORGE_WORKBENCH_HOST/PORT env vars, and the
// loopback defaults. The data dir defaults to ~/.hirdforge-workbench; a
// relative or empty data dir is an error — the server's on-disk state must
// not depend on the process working directory.
func ResolveConfig(overrideAddr string) (Config, error) {
	cfg := Config{
		Token: os.Getenv(envToken),
	}

	addr := overrideAddr
	if addr == "" {
		host := os.Getenv(envHost)
		if host == "" {
			host = defaultHost
		}
		port := os.Getenv(envPort)
		if port == "" {
			port = defaultPort
		}
		addr = net.JoinHostPort(host, port)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return Config{}, err
	}
	cfg.Addr = addr

	dataDir := os.Getenv(envDataDir)
	if dataDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Config{}, err
		}
		dataDir = filepath.Join(home, ".hirdforge-workbench")
	}
	if !filepath.IsAbs(dataDir) {
		return Config{}, &errRelativeDataDir{dataDir}
	}
	cfg.DataDir = dataDir

	for _, m := range strings.Split(os.Getenv(envModels), ",") {
		if m = strings.TrimSpace(m); m != "" {
			cfg.Models = append(cfg.Models, m)
		}
	}
	cfg.InferenceURL = os.Getenv(envInferURL)
	cfg.InferenceAPIKey = os.Getenv(envInferAPIKey)
	cfg.GiteaToken = os.Getenv(envGiteaToken)
	if rawHost := strings.TrimSpace(os.Getenv(scmspkg.EnvGiteaHost)); rawHost != "" {
		host, err := canonicalForgeHostSetting(rawHost)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", scmspkg.EnvGiteaHost, err)
		}
		cfg.GiteaHost = host
	}
	if cfg.GiteaToken != "" && cfg.GiteaHost == "" {
		return Config{}, fmt.Errorf("%s is set but %s is not: name the one forge host the token is for (e.g. git.example.com) — the token is never sent to any other host", envGiteaToken, scmspkg.EnvGiteaHost)
	}
	cfg.TLSCert = os.Getenv(envTLSCert)
	cfg.TLSKey = os.Getenv(envTLSKey)
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(os.Getenv(envPublicURL)), "/")
	cfg.KeyringKey = os.Getenv(envKeyringKey)
	if cfg.KeyringKey != "" {
		if err := validateKeyringKey(cfg.KeyringKey); err != nil {
			return Config{}, err
		}
	}
	seenPorts := map[uint16]struct{}{}
	for _, tok := range strings.Split(os.Getenv(envSandboxExtraPorts), ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		p, err := strconv.ParseUint(tok, 10, 16)
		if err != nil || p == 0 {
			return Config{}, fmt.Errorf("%s has invalid TCP port %q (expected 1-65535)", envSandboxExtraPorts, tok)
		}
		port := uint16(p)
		if _, ok := seenPorts[port]; ok {
			continue
		}
		seenPorts[port] = struct{}{}
		cfg.SandboxExtraPorts = append(cfg.SandboxExtraPorts, port)
	}
	slices.Sort(cfg.SandboxExtraPorts)

	// The native tool loop's per-turn round cap: unset takes the built-in
	// default; a value outside 1..sessionMaxToolRoundsBound is a
	// refuse-to-start naming the variable and the offending token (the same
	// convention as the sandbox ports above).
	cfg.MaxToolRounds = sessionMaxToolRounds
	if raw := strings.TrimSpace(os.Getenv(envMaxToolRounds)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > sessionMaxToolRoundsBound {
			return Config{}, fmt.Errorf("%s has invalid tool round cap %q (expected 1-%d)", envMaxToolRounds, raw, sessionMaxToolRoundsBound)
		}
		cfg.MaxToolRounds = n
	}

	cfg.VoiceSTTAPIKey = strings.TrimSpace(os.Getenv(envVoiceSTTAPIKey))
	cfg.VoiceSTTModel = strings.TrimSpace(os.Getenv(envVoiceSTTModel))
	cfg.VoiceTTSAPIKey = strings.TrimSpace(os.Getenv(envVoiceTTSAPIKey))
	cfg.VoiceTTSModel = strings.TrimSpace(os.Getenv(envVoiceTTSModel))
	cfg.VoiceTTSProvider = strings.ToLower(strings.TrimSpace(os.Getenv(envVoiceTTSProvider)))

	cfg.OpsdSocket = strings.TrimSpace(os.Getenv(envOpsdSocket))
	cfg.DefaultModel = os.Getenv(envDefaultModel)

	// Wave A2: exec sandbox backend. "host" (the default) and "docker" are
	// the only accepted values; anything else names the variable and the
	// offending token (the convention above).
	cfg.ExecSandboxMode = strings.ToLower(strings.TrimSpace(os.Getenv(envExecSandboxMode)))
	if cfg.ExecSandboxMode == "" {
		cfg.ExecSandboxMode = "host"
	}
	if cfg.ExecSandboxMode != "host" && cfg.ExecSandboxMode != "docker" {
		return Config{}, fmt.Errorf("%s has invalid sandbox mode %q (expected \"host\" or \"docker\")", envExecSandboxMode, os.Getenv(envExecSandboxMode))
	}
	cfg.ExecDockerImage = strings.TrimSpace(os.Getenv(envExecDockerImage))
	if cfg.ExecDockerImage == "" {
		cfg.ExecDockerImage = defaultExecDockerImage
	}
	cfg.SecretKey = os.Getenv(envSecretKey)
	cfg.OIDCIssuer = strings.TrimSpace(os.Getenv(envOIDCIssuer))
	cfg.OIDCClientID = strings.TrimSpace(os.Getenv(envOIDCClientID))
	cfg.OIDCClientSecret = os.Getenv(envOIDCClientSecret)
	cfg.OIDCRedirectURL = strings.TrimSpace(os.Getenv(envOIDCRedirectURL))
	cfg.TrustProxyHeaders = strings.TrimSpace(os.Getenv(envTrustProxyHeader)) == "1"
	if rawRoots := strings.TrimSpace(os.Getenv(envBrowseRoots)); rawRoots != "" {
		for _, entry := range filepath.SplitList(rawRoots) {
			entry = strings.TrimSpace(entry)
			if entry != "" && filepath.IsAbs(entry) {
				cfg.BrowseRoots = append(cfg.BrowseRoots, filepath.Clean(entry))
			}
		}
	}
	// The private-network opt-out is a bare "1": anything else leaves it unset
	// (the guards stay on), one unambiguous switch rather than a true/false
	// split.
	cfg.AllowPrivateNetwork = strings.TrimSpace(os.Getenv(envAllowPrivateNet)) == "1"
	// The optional environment banner (e.g. "STAGING"): served on /health
	// when non-empty so the web shell can render its amber staging banner.
	cfg.EnvBanner = strings.TrimSpace(os.Getenv(envBanner))
	// Loud at startup, not at first session: a default that is not an
	// allowed model is a misconfiguration the operator should see before
	// anything runs.
	if cfg.DefaultModel != "" && !slices.Contains(cfg.Models, cfg.DefaultModel) {
		return Config{}, fmt.Errorf("%s %q is not in the configured model list (%s)", envDefaultModel, cfg.DefaultModel, strings.Join(cfg.Models, ", "))
	}

	return cfg, nil
}

type errRelativeDataDir struct{ dir string }

func (e *errRelativeDataDir) Error() string {
	return "data dir must be absolute, got " + e.dir
}

// canonicalForgeHostSetting accepts a bare host, host:port, or a URL and
// returns the CanonicalHost form the forge adapter compares against.
func canonicalForgeHostSetting(raw string) (string, error) {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("unparsable forge host %q", raw)
		}
		raw = u.Host
	}
	if strings.ContainsAny(raw, "/@ ") {
		return "", fmt.Errorf("forge host %q must be a host, host:port, or URL", raw)
	}
	return scmspkg.CanonicalHost(raw)
}
