// Package catalog holds static, zero-configuration preset catalogs: popular
// OSS and cloud LLM endpoint presets, and 1-click MCP server presets. It is a
// pure data package: no imports outside the standard library, no server
// state, no network. Callers (UI, CLI, config tooling) render these presets;
// nothing here reads or writes anything.
package catalog

// Provider categories.
const (
	// CategoryLocal: runs on the operator's own machine or LAN.
	CategoryLocal = "local"
	// CategoryCloud: a vendor-hosted API.
	CategoryCloud = "cloud"
	// CategoryGateway: a proxy that fronts one or more backends.
	CategoryGateway = "gateway"
)

// Protocols spoken by a provider's API.
const (
	// ProtocolOpenAICompat: OpenAI chat-completions shape (also served by
	// most OSS servers).
	ProtocolOpenAICompat = "openai-compat"
	// ProtocolAnthropic: Anthropic Messages shape.
	ProtocolAnthropic = "anthropic"
	// ProtocolGemini: Google Generative Language shape.
	ProtocolGemini = "gemini"
)

// Provider is one preset for an inference endpoint a user may point Workbench
// (or any client) at.
type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Category is CategoryLocal, CategoryCloud, or CategoryGateway.
	Category string `json:"category"`
	// DefaultBaseURL is the endpoint URL most installs use.
	DefaultBaseURL string `json:"default_base_url"`
	// AuthEnvVar is the conventional environment variable that carries the
	// API key, when one is needed. Empty when no key is involved.
	AuthEnvVar string `json:"auth_env_var"`
	// RequiresKey reports whether requests must carry an API key.
	RequiresKey bool `json:"requires_key"`
	// KeyURL is the vendor's official API-key portal for hosted providers.
	// Empty for local / self-hosted servers.
	KeyURL string `json:"key_url,omitempty"`
	// Protocol is ProtocolOpenAICompat, ProtocolAnthropic, or ProtocolGemini.
	Protocol string `json:"protocol"`
	// SetupHint is a one-line instruction for getting the endpoint running.
	SetupHint string `json:"setup_hint"`
}

// providers is the catalog, ordered as the UI shows it.
var providers = []Provider{
	{
		ID:             "ollama",
		Name:           "Ollama",
		Category:       CategoryLocal,
		DefaultBaseURL: "http://localhost:11434/v1",
		RequiresKey:    false,
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Install Ollama and run `ollama pull <model>` — serves an OpenAI-compatible API on :11434 with no API key.",
	},
	{
		ID:             "llama-cpp",
		Name:           "llama.cpp Server",
		Category:       CategoryLocal,
		DefaultBaseURL: "http://localhost:8080/v1",
		RequiresKey:    false,
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Run `llama-server -m <model>.gguf --port 8080`; add an API key only if you pass `--api-key`.",
	},
	{
		ID:             "vllm",
		Name:           "vLLM",
		Category:       CategoryLocal,
		DefaultBaseURL: "http://localhost:8000/v1",
		RequiresKey:    true,
		AuthEnvVar:     "VLLM_API_KEY",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Run `vllm serve <model> --api-key <key>` and paste that same key here.",
	},
	{
		ID:             "lm-studio",
		Name:           "LM Studio",
		Category:       CategoryLocal,
		DefaultBaseURL: "http://localhost:1234/v1",
		RequiresKey:    false,
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Enable the local server in LM Studio's Developer tab — serves an OpenAI-compatible API on :1234 with no API key.",
	},
	{
		ID:             "openrouter",
		Name:           "OpenRouter",
		Category:       CategoryGateway,
		DefaultBaseURL: "https://openrouter.ai/api/v1",
		RequiresKey:    true,
		AuthEnvVar:     "OPENROUTER_API_KEY",
		KeyURL:         "https://openrouter.ai/keys",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Create an API key at openrouter.ai/keys and paste it here to access models across providers.",
	},
	{
		ID:             "litellm",
		Name:           "LiteLLM Proxy",
		Category:       CategoryGateway,
		DefaultBaseURL: "http://localhost:4000/v1",
		RequiresKey:    true,
		AuthEnvVar:     "LITELLM_API_KEY",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Run `litellm --config config.yaml` and paste your LiteLLM master or virtual key.",
	},
	{
		ID:             "anthropic",
		Name:           "Anthropic",
		Category:       CategoryCloud,
		DefaultBaseURL: "https://api.anthropic.com/v1",
		RequiresKey:    true,
		AuthEnvVar:     "ANTHROPIC_API_KEY",
		KeyURL:         "https://console.anthropic.com/settings/keys",
		Protocol:       ProtocolAnthropic,
		SetupHint:      "Create an API key at console.anthropic.com/settings/keys and paste it here.",
	},
	{
		ID:             "openai",
		Name:           "OpenAI",
		Category:       CategoryCloud,
		DefaultBaseURL: "https://api.openai.com/v1",
		RequiresKey:    true,
		AuthEnvVar:     "OPENAI_API_KEY",
		KeyURL:         "https://platform.openai.com/api-keys",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Create an API key at platform.openai.com/api-keys and paste it here.",
	},
	{
		ID:             "gemini",
		Name:           "Google Gemini",
		Category:       CategoryCloud,
		DefaultBaseURL: "https://generativelanguage.googleapis.com/v1beta/openai",
		RequiresKey:    true,
		AuthEnvVar:     "GEMINI_API_KEY",
		KeyURL:         "https://aistudio.google.com/apikey",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Create a Google AI Studio key at aistudio.google.com/apikey and paste it here — uses Gemini's OpenAI-compatible API.",
	},
	{
		ID:             "groq",
		Name:           "Groq",
		Category:       CategoryCloud,
		DefaultBaseURL: "https://api.groq.com/openai/v1",
		RequiresKey:    true,
		AuthEnvVar:     "GROQ_API_KEY",
		KeyURL:         "https://console.groq.com/keys",
		Protocol:       ProtocolOpenAICompat,
		SetupHint:      "Create an API key at console.groq.com/keys and paste it here.",
	},
}

// Providers returns the whole catalog in display order.
func Providers() []Provider {
	out := make([]Provider, len(providers))
	copy(out, providers)
	return out
}

// LookupProvider finds a provider by ID. ok is false when no provider has it.
func LookupProvider(id string) (Provider, bool) {
	for _, p := range providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}
