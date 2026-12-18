// The fresh-install posture: HIRDFORGE_WORKBENCH_MODEL is unset and the
// endpoints live only in SQLite (the FirstRunWizard writes rows, never the
// env). A Chat thread's first message must resolve a model from the
// endpoint's probed list with zero dropdown clicking — the OSS launch
// blocker where every new user hit "no model configured".
package main

import (
	"net/http"
	"strings"
	"testing"
)

// freshInstallServer is the FirstRunWizard posture: no env model list, no
// env default model — the store's endpoint rows (probed) are the only model
// source.
func freshInstallServer(t *testing.T) *testServer {
	t.Helper()
	return newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = ""
	})
}

// TestChatTurnResolvesDefaultEndpointModel: chat thread, no thread selectors,
// one DB endpoint probed with [foo]. The first message must resolve "foo"
// from the store's default endpoint (the first live row) — no env, no clicks.
func TestChatTurnResolvesDefaultEndpointModel(t *testing.T) {
	stub := newModelsStub(t, "foo")
	h := freshInstallServer(t)

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "wizard", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("first chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "foo" {
		t.Fatalf("chat turn = %v, want finished on model foo", done)
	}
	if !strings.Contains(stub.body(1), `"model":"foo"`) {
		t.Fatalf("wire body = %s, want the model on the wire", stub.body(1))
	}
}

// TestChatTurnFallsBackToFirstEndpoint: the store holds a live endpoint row
// that is neither the migrated "default" row nor the env URL. Patching the
// chat thread to it must resolve the first probed model with no model
// override anywhere — the picker's zero-click path.
func TestChatTurnFallsBackToFirstEndpoint(t *testing.T) {
	stub := newModelsStub(t, "bar", "baz")
	h := freshInstallServer(t)

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "custom-lane", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"endpoint_id": str(ep, "id"),
	})
	if code != http.StatusOK {
		t.Fatalf("patch endpoint: code = %d", code)
	}
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "bar" {
		t.Fatalf("chat turn = %v, want finished on first probed model bar", done)
	}
}

// TestChatTurnNoModelStillActionableError: no env model, an env-implicit
// endpoint with no probe — the error must stay actionable (Settings ->
// Endpoints, the env var, or an override), never a bare "no model
// configured".
func TestChatTurnNoModelStillActionableError(t *testing.T) {
	h := freshInstallServer(t)
	h.srv.cfg.InferenceURL = "http://127.0.0.1:1"
	h.srv.cfg.InferenceAPIKey = "k"
	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, body := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/sessions", map[string]any{"task": "hello"})
	if code != http.StatusBadRequest {
		t.Fatalf("session start: status = %d, body = %v", code, body)
	}
	errMsg := str(body, "error")
	for _, want := range []string{"no model configured", envDefaultModel, "model_override", "Settings -> Endpoints"} {
		if !strings.Contains(errMsg, want) {
			t.Errorf("error %q must mention %q", errMsg, want)
		}
	}
}

// TestChatTurnPluginHarnessPicksOwnDefaultModel: the antigravity-style chat
// (a provider-backed harness that talks to its own API, not the LiteLLM
// endpoint) with no env model, no thread model override, and no endpoint at
// all must start its first message cleanly: the harness picks its own default
// model. The old "no model configured" error must never fire on this path.
func TestChatTurnPluginHarnessPicksOwnDefaultModel(t *testing.T) {
	h := freshInstallServer(t)
	h.srv.sandboxReady = true
	plug := &reviewFake{id: "antifake", models: []string{"gemini-4-neon", "gemini-4-flash"}}
	h.srv.harnesses["antifake"] = plug

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi", "harness_id": "antifake"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("first chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" {
		t.Fatalf("chat turn = %v, want finished on the harness's own default model", done)
	}
	specs := plug.snapshot()
	if len(specs) == 0 {
		t.Fatalf("the plugin harness never ran a turn")
	}
	if specs[0].Model != "" {
		t.Errorf("turn spec model = %q, want empty (the harness picks its own default)", specs[0].Model)
	}
	if specs[0].Endpoint.ID != "" {
		t.Errorf("turn spec endpoint = %v, want none (a provider-backed harness does not route through the LiteLLM endpoint)", specs[0].Endpoint)
	}
}

// TestChatPatchSwitchToPluginHarnessAcceptsItsModels: a native chat with a
// pinned local model (and an endpoint) switched to antigravity-style plugin
// harness in one PATCH must accept a model from the harness's own catalog —
// never validated against s.cfg.Models or the endpoint's list, and the stale
// local override must not survive the switch.
func TestChatPatchSwitchToPluginHarnessAcceptsItsModels(t *testing.T) {
	stub := newModelsStub(t, "foo")
	h := freshInstallServer(t)
	h.srv.sandboxReady = true
	h.srv.harnesses["antifake"] = &reviewFake{id: "antifake", models: []string{"gemini-4-neon", "gemini-4-flash"}}

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "wizard", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}
	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{
		"title": "hi", "endpoint_id": str(ep, "id"), "model_override": "foo",
	})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")

	// One PATCH: switch onto the plugin harness AND name its own model. The
	// model is checked against the harness it will run on, never against the
	// endpoint's list or the (unset) env model list.
	code, th := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"harness_id": "antifake",
		"model":      "gemini-4-neon",
	})
	if code != http.StatusOK {
		t.Fatalf("switch to antigravity-style harness: status = %d, body = %v", code, th)
	}
	if str(th, "harness_id") != "antifake" {
		t.Errorf("thread harness = %q, want antifake", str(th, "harness_id"))
	}

	// A separate PATCH naming the harness's other model with the endpoint
	// untouched: still accepted — the plugin catalog is the list now.
	code, th = h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{
		"model": "gemini-4-flash",
	})
	if code != http.StatusOK {
		t.Fatalf("patch harness model: status = %d, body = %v", code, th)
	}
	if str(th, "model_override") != "gemini-4-flash" {
		t.Errorf("model_override = %q, want gemini-4-flash", str(th, "model_override"))
	}

	// The chat then starts its turn cleanly on the plugin harness: no
	// "no model configured" anywhere on this path.
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" {
		t.Fatalf("chat turn = %v, want finished on the plugin harness", done)
	}
}

// TestChatPatchPluginHarnessModelRejectedWhenUnknown: pinning a chat thread
// to a model the plugin harness does not offer must 400 loudly with the
// harness naming its list — the picker's guard, mirrored server-side.
func TestChatPatchPluginHarnessModelRejectedWhenUnknown(t *testing.T) {
	h := freshInstallServer(t)
	h.srv.sandboxReady = true
	h.srv.harnesses["antifake"] = &reviewFake{id: "antifake", models: []string{"gemini-4-neon"}}

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi", "harness_id": "antifake"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, body := h.reqJSON(http.MethodPatch, "/api/v1/threads/"+tid, map[string]any{"model": "not-a-plugin-model"})
	if code != http.StatusBadRequest {
		t.Fatalf("patch model: status = %d, body = %v", code, body)
	}
	if !strings.Contains(str(body, "error"), "not offered by harness antifake") {
		t.Errorf("error = %q, want it to name the harness's offered models", str(body, "error"))
	}
}

// TestChatTurnDefaultModelPrecedenceOverEndpointProbe: when a server default
// model IS configured (with no env allowlist, so the endpoint probe is the
// allowed list), resolveModel must honor DefaultModel rather than shadowing it
// with the endpoint's alphabetically first probed model.
func TestChatTurnDefaultModelPrecedenceOverEndpointProbe(t *testing.T) {
	stub := newModelsStub(t, "alpha", "zeta")
	h := newTestServerWith(t, func(c *Config) {
		c.Models = nil
		c.DefaultModel = "zeta"
	})

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "wizard", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}
	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "zeta" {
		t.Fatalf("chat turn = %v, want finished on DefaultModel zeta (not alpha)", done)
	}
}

// TestPickBestChatModelFiltersNonChatModels verifies that fallback model
// selection skips embedding, reranker, transcription, TTS, image, moderation,
// and realtime/audio-only models when any chat-capable model is available,
// while falling back gracefully if every model looks non-chat.
func TestPickBestChatModelFiltersNonChatModels(t *testing.T) {
	cases := []struct {
		name   string
		models []string
		want   string
	}{
		{
			name:   "skips embeddings and bge to pick gpt-4o-mini",
			models: []string{"bge-large-en", "gpt-4o-mini", "text-embedding-3-small"},
			want:   "gpt-4o-mini",
		},
		{
			name: "skips all non-chat categories case-insensitively",
			models: []string{
				"all-minilm-l6-v2",
				"BAAI/bge-m3",
				"code-search-babbage-001",
				"DALL-E-3",
				"e5-large-v2",
				"gpt-4o-audio-preview",
				"gpt-4o-mini-transcribe",
				"gpt-4o-realtime-preview",
				"gpt-audio",
				"gpt-image-1",
				"gpt-realtime",
				"imagen-3.0-generate-002",
				"jina-embeddings-v3",
				"kokoro-82m",
				"mxbai-embed-large",
				"nomic-embed-text",
				"omni-moderation-latest",
				"rerank-english-v3",
				"snowflake-arctic-embed",
				"speech-to-text-1",
				"text-similarity-ada-001",
				"tts-1-hd",
				"whisper-1",
				"llama-3.3-70b",
			},
			want: "llama-3.3-70b",
		},
		{
			name:   "falls back to first non-empty model if all look non-chat",
			models: []string{"", "  ", "bge-large-en", "nomic-embed-text"},
			want:   "bge-large-en",
		},
		{
			name:   "empty or whitespace list returns empty",
			models: []string{"", "   "},
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pickBestChatModel(tc.models)
			if got != tc.want {
				t.Fatalf("pickBestChatModel(%v) = %q, want %q", tc.models, got, tc.want)
			}
		})
	}
}

// TestChatTurnMultiModelEndpointSkipsNonChatModels verifies end-to-end that a
// multi-model endpoint exposing ["bge-large-en", "gpt-4o-mini", "text-embedding-3-small"]
// routes the first chat message to "gpt-4o-mini" (not alphabetically first "bge-large-en").
func TestChatTurnMultiModelEndpointSkipsNonChatModels(t *testing.T) {
	stub := newModelsStub(t, "bge-large-en", "gpt-4o-mini", "text-embedding-3-small")
	h := freshInstallServer(t)

	code, ep := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "openai-multi", "base_url": stub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create endpoint: status = %d, body = %v", code, ep)
	}

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("first chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "gpt-4o-mini" {
		t.Fatalf("chat turn = %v, want finished on gpt-4o-mini (not bge-large-en)", done)
	}
	if !strings.Contains(stub.body(1), `"model":"gpt-4o-mini"`) {
		t.Fatalf("wire body = %s, want gpt-4o-mini", stub.body(1))
	}
}

// TestChatTurnHealthyEndpointWinsOverEarlierBrokenEndpoint verifies that when
// an earlier endpoint A failed its probe (or returned 0 models) and the user
// subsequently connected healthy endpoint B, a bare chat routes to healthy B.
func TestChatTurnHealthyEndpointWinsOverEarlierBrokenEndpoint(t *testing.T) {
	healthyStub := newModelsStub(t, "gpt-4o-mini")
	emptyStub := newModelsStub(t) // 0 models
	h := freshInstallServer(t)

	// Endpoint A1: unreachable (probe error) named "default".
	code, epBroken := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "default", "base_url": "http://127.0.0.1:1/v1",
	})
	if code != http.StatusCreated {
		t.Fatalf("create broken endpoint: status = %d, body = %v", code, epBroken)
	}
	// Endpoint A2: reachable but 0 models.
	code, epEmpty := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "empty", "base_url": emptyStub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create empty endpoint: status = %d, body = %v", code, epEmpty)
	}
	// Endpoint B: healthy with gpt-4o-mini.
	code, epHealthy := h.reqJSON(http.MethodPost, "/api/v1/endpoints", map[string]any{
		"name": "OpenAI", "base_url": healthyStub.base(),
	})
	if code != http.StatusCreated {
		t.Fatalf("create healthy endpoint: status = %d, body = %v", code, epHealthy)
	}

	got := h.srv.defaultEndpointForFallback()
	if got == nil || got.ID != str(epHealthy, "id") {
		t.Fatalf("defaultEndpointForFallback() = %v, want healthy endpoint %s", got, str(epHealthy, "id"))
	}

	code, chat := h.reqJSON(http.MethodPost, "/api/v1/chats", map[string]any{"title": "hi"})
	if code != http.StatusCreated {
		t.Fatalf("create chat: status = %d, body = %v", code, chat)
	}
	tid := str(chat, "id")
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{"text": "hello"})
	if code != http.StatusAccepted {
		t.Fatalf("first chat message: status = %d, body = %v", code, ses)
	}
	done := waitTerminal(t, h, str(ses, "id"))
	if str(done, "status") != "finished" || str(done, "model") != "gpt-4o-mini" {
		t.Fatalf("chat turn = %v, want finished on healthy endpoint model gpt-4o-mini", done)
	}
	if healthyStub.calls() == 0 {
		t.Fatal("expected healthy endpoint to receive completion call")
	}
}
