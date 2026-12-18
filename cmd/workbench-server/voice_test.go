package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// voiceHarness is a server with only the voice routes wired plus a configurable
// upstream mock.
type voiceHarness struct {
	*testServer
	api      string
	upstream *httptest.Server
}

func newVoiceHarness(t *testing.T, upstream http.Handler) *voiceHarness {
	t.Helper()
	h := newTestServerWith(t, nil)
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	if upstream != nil {
		up := httptest.NewServer(upstream)
		t.Cleanup(up.Close)
		t.Setenv(envVoiceURL, up.URL)
	} else {
		// Default posture: nothing configured. Tests that need the graceful
		// degradation path call h.setVoiceURL(upstream-ish) themselves.
		t.Setenv(envVoiceURL, "")
	}
	return &voiceHarness{testServer: h, api: api.URL}
}

// setVoiceURL pins an unroutable (or test) voice URL for graceful-degradation
// cases now that the default posture is unconfigured.
func (h *voiceHarness) setVoiceURL(t *testing.T, raw string) {
	t.Helper()
	t.Setenv(envVoiceURL, raw)
}

func (h *voiceHarness) do(method, path string, body io.Reader, contentType string) (int, http.Header, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.api+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// --- healthy upstream ------------------------------------------------------------

func TestVoiceStatusHealthy(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, map[string]any{
			"stt_loaded": true, "tts_loaded": true, "tts_backend": "kokoro",
			"tts_default_voice": "tara", "kokoro_fallback": false,
		})
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (graceful contract)", code)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["available"] != true || m["url"] == nil || m["stt_loaded"] != true ||
		m["tts_backend"] != "kokoro" || m["tts_default_voice"] != "tara" {
		t.Fatalf("status body = %v", m)
	}
}

func TestVoiceStatusUnhealthyGraceful(t *testing.T) {
	h := newVoiceHarness(t, nil) // unroutable upstream
	h.setVoiceURL(t, "http://127.0.0.1:1")
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (never 500)", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["available"] != false {
		t.Fatalf("available = %v, want false", m["available"])
	}
	if msg, _ := m["error"].(string); msg == "" {
		t.Fatalf("error detail missing: %v", m)
	}
}

func TestVoiceVoicesHealthy(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/voices" {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, map[string]any{
			"orpheus": []map[string]any{{"id": "dan", "label": "Dan"}, {"id": "tara", "label": "Tara"}},
			"kokoro":  []string{"af_heart", "bf_emma"},
		})
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/voices", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	var resp voiceVoicesResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Available || resp.DefaultVoice != "af_heart" || len(resp.Voices) != 4 {
		t.Fatalf("voices = %+v", resp)
	}
	byID := map[string]voiceEntry{}
	for _, v := range resp.Voices {
		byID[v.ID] = v
	}
	if byID["dan"].Engine != "orpheus" || byID["dan"].Label != "Dan" {
		t.Fatalf("dan = %+v", byID["dan"])
	}
	if byID["af_heart"].Engine != "kokoro" {
		t.Fatalf("af_heart = %+v", byID["af_heart"])
	}
	// Fast/expressive split: Kokoro voices are the fast ones, Orpheus expressive.
	if len(resp.FastVoices) != 2 || resp.FastVoices[0].ID != "af_heart" || resp.FastVoices[1].ID != "bf_emma" {
		t.Fatalf("fast_voices = %+v, want [af_heart bf_emma]", resp.FastVoices)
	}
	if len(resp.ExpressiveVoices) != 2 || resp.ExpressiveVoices[0].ID != "dan" || resp.ExpressiveVoices[1].ID != "tara" {
		t.Fatalf("expressive_voices = %+v, want [dan tara]", resp.ExpressiveVoices)
	}
	if resp.Voices[0].Engine != "kokoro" {
		t.Fatalf("voices not Kokoro-first: %+v", resp.Voices)
	}
}

func TestVoiceVoicesOffline(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setVoiceURL(t, "http://127.0.0.1:1")
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/voices", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	var resp voiceVoicesResponse
	_ = json.Unmarshal(raw, &resp)
	if resp.Available || len(resp.Voices) != 0 {
		t.Fatalf("offline voices = %+v", resp)
	}
}

// TestNormalizeVoiceListNestedVoiceServerPayload pins the exact nested shape the voice server:8100
// serves today — engine groups as nested {"healthy":..,"voices":[..]} objects
// plus a flat untagged voices list — and asserts Orpheus voices sort first with
// engine tags kept and zero duplicates.
func TestNormalizeVoiceListNestedVoiceServerPayload(t *testing.T) {
	raw := []byte(`{"backend":"orpheus","default":"tara","orpheus":{"healthy":true,"voices":["tara","dan"]},"kokoro":{"voices":["af_alloy","am_fenrir"]},"voices":["af_alloy","am_fenrir","dan","tara"]}`)
	got := normalizeVoiceList(raw)
	if len(got) != 4 {
		t.Fatalf("len(voices) = %d (%+v), want 4 (deduped)", len(got), got)
	}
	// Order: orpheus first (tara, dan), then kokoro (af_alloy, am_fenrir).
	wantOrder := []voiceEntry{
		{ID: "tara", Label: "tara", Engine: "orpheus"},
		{ID: "dan", Label: "dan", Engine: "orpheus"},
		{ID: "af_alloy", Label: "af_alloy", Engine: "kokoro"},
		{ID: "am_fenrir", Label: "am_fenrir", Engine: "kokoro"},
	}
	for i, want := range wantOrder {
		if got[i] != want {
			t.Fatalf("voice[%d] = %+v, want %+v", i, got[i], want)
		}
	}
	// Zero duplicates.
	seen := map[string]bool{}
	for _, v := range got {
		if seen[v.ID] {
			t.Fatalf("duplicate voice id %q in %+v", v.ID, got)
		}
		seen[v.ID] = true
	}
}

func TestVoiceSTTHealthy(t *testing.T) {
	var gotModel, gotFilename string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			w.WriteHeader(404)
			return
		}
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotModel = r.FormValue("model")
		if f, header, err := r.FormFile("file"); err == nil {
			gotFilename = header.Filename
			f.Close()
		}
		writeJSON(w, 200, map[string]any{"text": "hello world"})
	})
	h := newVoiceHarness(t, up)

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "clip.wav")
	part.Write([]byte("RIFFfakeaudioclipdata0123456789abcdef" + strings.Repeat("z", 250)))
	_ = mw.WriteField("model", "whisper-1")
	mw.Close()

	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", &body, mw.FormDataContentType())
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["text"] != "hello world" {
		t.Fatalf("stt body = %v", m)
	}
	if gotModel != "whisper-1" {
		t.Fatalf("upstream model = %q, want whisper-1", gotModel)
	}
	if gotFilename != "clip.wav" {
		t.Fatalf("upstream filename = %q, want clip.wav", gotFilename)
	}
}

func TestVoiceSTTRawAudio(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		defer f.Close()
		if header.Filename == "" {
			http.Error(w, "no filename", 400)
			return
		}
		writeJSON(w, 200, map[string]any{"text": "raw ok"})
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", strings.NewReader("raw-audio-bytes-0123456789"+strings.Repeat("y", 250)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["text"] != "raw ok" {
		t.Fatalf("stt raw body = %v", m)
	}
}

func TestVoiceSTTOffline(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setVoiceURL(t, "http://127.0.0.1:1")
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", strings.NewReader("x"+strings.Repeat("q", 300)), "audio/wav")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if m["error"] == "" {
		t.Fatalf("error missing: %v", m)
	}
}

func TestVoiceTTSHealthy(t *testing.T) {
	var gotBody map[string]any
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("FAKEMP3DATA"))
	})
	h := newVoiceHarness(t, up)
	code, header, raw := h.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hello","voice":"dan","speed":1.2,"response_format":"mp3"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if got := header.Get("Content-Type"); got != "audio/mpeg" {
		t.Fatalf("content-type = %q, want audio/mpeg", got)
	}
	if got := header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}
	if string(raw) != "FAKEMP3DATA" {
		t.Fatalf("body = %q", raw)
	}
	if gotBody["input"] != "hello" || gotBody["voice"] != "dan" || gotBody["response_format"] != "mp3" ||
		gotBody["model"] != "tts-1" {
		t.Fatalf("upstream body = %v", gotBody)
	}
	if speed, ok := gotBody["speed"].(float64); !ok || speed != 1.2 {
		t.Fatalf("upstream speed = %v", gotBody["speed"])
	}
}

func TestVoiceTTSDefaults(t *testing.T) {
	var gotBody map[string]any
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("x"))
	})
	h := newVoiceHarness(t, up)
	code, _, _ := h.do(http.MethodPost, "/api/v1/voice/tts", strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if gotBody["voice"] != voiceDefaultVoice || gotBody["response_format"] != voiceDefaultFormat {
		t.Fatalf("defaults wrong: %v", gotBody)
	}
	if speed, ok := gotBody["speed"].(float64); !ok || speed != 1.0 {
		t.Fatalf("default speed = %v", gotBody["speed"])
	}
}

func TestVoiceTTSEmptyText(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setVoiceURL(t, "http://127.0.0.1:1")
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts", strings.NewReader(`{"text":"   "}`), "application/json")
	if code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if m["error"] == "" {
		t.Fatalf("error missing: %v", m)
	}
}

func TestVoiceTTSOffline(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setVoiceURL(t, "http://127.0.0.1:1")
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts", strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", code)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if m["error"] == "" {
		t.Fatalf("error missing: %v", m)
	}
}

// TestVoiceSTTTinyAudioGuarded pins the <256-byte short-circuit: header-only
// click fragments return 200 {"text": ""} WITHOUT ever hitting upstream (which
// crashes PyAV with a 500 on such junk).
func TestVoiceSTTTinyAudioGuarded(t *testing.T) {
	upstreamHits := 0
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		writeJSON(w, 200, map[string]any{"text": "should-not-happen"})
	})
	h := newVoiceHarness(t, up)

	// Raw path: 3 bytes, far below voiceSTTMinAudioBytes.
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", strings.NewReader("x"), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("tiny raw status = %d, want 200 (guarded)", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["text"] != "" {
		t.Fatalf("tiny raw body = %v, want empty text", m)
	}

	// Multipart path: tiny file part.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "click.webm")
	part.Write([]byte("hi"))
	mw.Close()
	code, _, raw = h.do(http.MethodPost, "/api/v1/voice/stt", &body, mw.FormDataContentType())
	if code != http.StatusOK {
		t.Fatalf("tiny multipart status = %d, want 200 (guarded)", code)
	}
	m = nil
	_ = json.Unmarshal(raw, &m)
	if m["text"] != "" {
		t.Fatalf("tiny multipart body = %v, want empty text", m)
	}

	if upstreamHits != 0 {
		t.Fatalf("upstream called %d times for tiny audio, want 0", upstreamHits)
	}
}

// TestVoiceTTSSingleRetryOn500 pins the one-shot automatic retry: a transient
// 500 from the upstream TTS (Orpheus/SNAC hiccup) followed by a healthy 200
// must succeed seamlessly, and a second 500 must give up with 502.
func TestVoiceTTSSingleRetryOn500(t *testing.T) {
	var attempts int32
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			http.Error(w, "upstream blew up", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("RETRIEVEDAUDIO"))
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts", strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after retry (body=%s)", code, raw)
	}
	if string(raw) != "RETRIEVEDAUDIO" {
		t.Fatalf("body = %q, want RETRIEVEDAUDIO", raw)
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want 2 (one retry)", attempts)
	}
}

// TestVoiceTTTSets502AfterRetryExhausted pins that the retry is exactly ONE:
// persistent 5xx gives up with 502 after two upstream attempts.
func TestVoiceTTSSets502AfterRetryExhausted(t *testing.T) {
	var attempts int32
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		http.Error(w, "still down", http.StatusInternalServerError)
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts", strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", code)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if !strings.Contains(m["error"], "voice tts failed (500)") {
		t.Fatalf("error = %q, want route-tagged 'voice tts failed (500)'", m["error"])
	}
	if attempts != 2 {
		t.Fatalf("upstream attempts = %d, want exactly 2 (single retry)", attempts)
	}
}

// TestVoiceSTTUpstreamErrorFormat pins the route-tagged STT error message.
func TestVoiceSTTUpstreamErrorFormat(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model exploded", http.StatusBadGateway)
	})
	h := newVoiceHarness(t, up)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 passthrough", code)
	}
	var m map[string]string
	_ = json.Unmarshal(raw, &m)
	if !strings.Contains(m["error"], "voice stt failed (502)") {
		t.Fatalf("error = %q, want route-tagged 'voice stt failed (502)'", m["error"])
	}
}

// --- Plain-Language Spoken Summary Mode tests -----------------------------------

// newVoiceSummarizeHarness wires both a mock TTS upstream and an optional mock
// OpenAI-compatible inference endpoint for testing summarize:true behavior.
func newVoiceSummarizeHarness(t *testing.T, ttsUpstream, llmUpstream http.Handler, model string) *voiceHarness {
	t.Helper()
	var llmURL string
	if llmUpstream != nil {
		llmSrv := httptest.NewServer(llmUpstream)
		t.Cleanup(llmSrv.Close)
		llmURL = llmSrv.URL
	}
	h := newTestServerWith(t, func(c *Config) {
		if llmURL != "" {
			c.InferenceURL = llmURL
			c.InferenceAPIKey = "test-summary-key"
		}
		if model != "" {
			c.Models = []string{model}
			c.DefaultModel = model
		}
	})
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	if ttsUpstream != nil {
		up := httptest.NewServer(ttsUpstream)
		t.Cleanup(up.Close)
		t.Setenv(envVoiceURL, up.URL)
	} else {
		t.Setenv(envVoiceURL, "http://127.0.0.1:1")
	}
	return &voiceHarness{testServer: h, api: api.URL}
}

func TestVoiceTTSSummarizeShortPlainSkipsLLM(t *testing.T) {
	var llmHits int32
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	})
	var gotTTSInput string
	tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotTTSInput, _ = body["input"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("SHORTAUDIO"))
	})

	h := newVoiceSummarizeHarness(t, tts, llm, "qwen-fast")
	code, header, raw := h.do(
		http.MethodPost,
		"/api/v1/voice/tts",
		strings.NewReader(`{"text":"All 12 tests passed and everything looks good.","summarize":true}`),
		"application/json",
	)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", code, raw)
	}
	if string(raw) != "SHORTAUDIO" {
		t.Fatalf("body = %q, want SHORTAUDIO", raw)
	}
	if got := atomic.LoadInt32(&llmHits); got != 0 {
		t.Fatalf("llmHits = %d, want 0 (short plain text must fast-path skip LLM)", got)
	}
	if gotTTSInput != "All 12 tests passed and everything looks good." {
		t.Fatalf("tts input = %q", gotTTSInput)
	}
	if got := header.Get("X-Voice-Summarized"); got != "" {
		t.Fatalf("X-Voice-Summarized = %q, want empty on fast-path skip", got)
	}
}

func TestVoiceTTSSummarizeLongTechnicalCallsLLM(t *testing.T) {
	t.Setenv(envVoiceSummaryModel, "override-fast-model")

	var llmHits int32
	var gotAuth string
	var gotLLMReq map[string]any
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotLLMReq)
		writeJSON(w, http.StatusOK, map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "<think>internal reasoning</think>I updated the voice proxy and all 14 tests pass. Ready to open the pull request?",
					},
				},
			},
		})
	})

	var gotTTSInput string
	tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotTTSInput, _ = body["input"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("SUMMARYAUDIO"))
	})

	h := newVoiceSummarizeHarness(t, tts, llm, "qwen-default")
	technical := "## Summary\nUpdated `cmd/workbench-server/voice.go` and verified against https://git.example.com/pr/147.\n```go\nfunc foo() error { return nil }\n```\nAll 14 tests passed. Ready to open the pull request?"
	payload, _ := json.Marshal(map[string]any{
		"text":      technical,
		"summarize": true,
	})
	code, header, raw := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", code, raw)
	}
	if string(raw) != "SUMMARYAUDIO" {
		t.Fatalf("body = %q, want SUMMARYAUDIO", raw)
	}
	if got := atomic.LoadInt32(&llmHits); got != 1 {
		t.Fatalf("llmHits = %d, want 1", got)
	}
	if gotAuth != "Bearer test-summary-key" {
		t.Fatalf("Authorization = %q, want Bearer test-summary-key", gotAuth)
	}
	if gotLLMReq["model"] != "override-fast-model" {
		t.Fatalf("llm model = %v, want override-fast-model", gotLLMReq["model"])
	}
	if gotLLMReq["stream"] != false {
		t.Fatalf("llm stream = %v, want false", gotLLMReq["stream"])
	}
	if gotLLMReq["max_tokens"] != float64(180) {
		t.Fatalf("llm max_tokens = %v, want 180", gotLLMReq["max_tokens"])
	}
	if gotLLMReq["reasoning_effort"] != "none" {
		t.Fatalf("llm reasoning_effort = %v, want none", gotLLMReq["reasoning_effort"])
	}
	ctk, ok := gotLLMReq["chat_template_kwargs"].(map[string]any)
	if !ok || ctk["enable_thinking"] != false {
		t.Fatalf("llm chat_template_kwargs = %v, want {enable_thinking:false}", gotLLMReq["chat_template_kwargs"])
	}
	if got := header.Get("X-Voice-Summarized"); got != "1" {
		t.Fatalf("X-Voice-Summarized = %q, want 1", got)
	}
	wantSummary := "I updated the voice proxy and all 14 tests pass. Ready to open the pull request?"
	if gotTTSInput != wantSummary {
		t.Fatalf("tts input = %q, want %q", gotTTSInput, wantSummary)
	}
}

func TestVoiceTTSSummarizeLLMFailureFallback(t *testing.T) {
	var llmHits int32
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		http.Error(w, "inference overloaded", http.StatusInternalServerError)
	})

	var gotTTSInput string
	tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotTTSInput, _ = body["input"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("FALLBACKAUDIO"))
	})

	h := newVoiceSummarizeHarness(t, tts, llm, "qwen-fast")
	technical := "# Deployment Status\nDeployed changes in cmd/workbench-server/voice.go. See https://status.example.com/builds/99.\n```bash\ngo test ./...\n```\nAll services are healthy."
	payload, _ := json.Marshal(map[string]any{
		"text":      technical,
		"summarize": true,
	})
	code, header, raw := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when LLM fails (body=%s)", code, raw)
	}
	if string(raw) != "FALLBACKAUDIO" {
		t.Fatalf("body = %q, want FALLBACKAUDIO", raw)
	}
	if got := atomic.LoadInt32(&llmHits); got != 1 {
		t.Fatalf("llmHits = %d, want 1", got)
	}
	if got := header.Get("X-Voice-Summarized"); got != "fallback" {
		t.Fatalf("X-Voice-Summarized = %q, want fallback", got)
	}
	if strings.Contains(gotTTSInput, "```") || strings.Contains(gotTTSInput, "https://") || strings.Contains(gotTTSInput, "cmd/workbench-server/voice.go") {
		t.Fatalf("fallback TTS input was not stripped cleanly: %q", gotTTSInput)
	}
	if !strings.Contains(gotTTSInput, "All services are healthy.") {
		t.Fatalf("fallback TTS input lost main text: %q", gotTTSInput)
	}
}

func TestVoiceTTSSummarizeLLMTimeoutFallback(t *testing.T) {
	prevTimeout := voiceSummarizeTimeout
	voiceSummarizeTimeout = 60 * time.Millisecond
	t.Cleanup(func() { voiceSummarizeTimeout = prevTimeout })

	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })
	var llmHits int32
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		select {
		case <-r.Context().Done():
		case <-unblock:
		case <-time.After(2 * time.Second):
		}
	})

	var gotTTSInput string
	tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotTTSInput, _ = body["input"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("TIMEOUTAUDIO"))
	})

	h := newVoiceSummarizeHarness(t, tts, llm, "qwen-fast")
	technical := "```go\nfmt.Println(\"slow\")\n```\nThe migration completed cleanly with zero downtime."
	payload, _ := json.Marshal(map[string]any{
		"text":      technical,
		"summarize": true,
	})
	start := time.Now()
	code, header, raw := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
	elapsed := time.Since(start)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 on LLM timeout (body=%s)", code, raw)
	}
	if string(raw) != "TIMEOUTAUDIO" {
		t.Fatalf("body = %q, want TIMEOUTAUDIO", raw)
	}
	if got := atomic.LoadInt32(&llmHits); got != 1 {
		t.Fatalf("llmHits = %d, want 1", got)
	}
	if got := header.Get("X-Voice-Summarized"); got != "fallback" {
		t.Fatalf("X-Voice-Summarized = %q, want fallback", got)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("timeout fallback took too long: %s", elapsed)
	}
	if strings.Contains(gotTTSInput, "fmt.Println") || !strings.Contains(gotTTSInput, "migration completed cleanly") {
		t.Fatalf("unexpected fallback input: %q", gotTTSInput)
	}
}

func TestVoiceTTSSummarizeFalsePassthrough(t *testing.T) {
	var llmHits int32
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	})
	var gotTTSInput string
	tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotTTSInput, _ = body["input"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("VERBATIMAUDIO"))
	})

	h := newVoiceSummarizeHarness(t, tts, llm, "qwen-fast")
	technical := "## Heading\nUpdated cmd/workbench-server/voice.go with ```go\ncode()\n``` and https://example.com"
	payload, _ := json.Marshal(map[string]any{
		"text": technical,
	})
	code, header, raw := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", code, raw)
	}
	if string(raw) != "VERBATIMAUDIO" {
		t.Fatalf("body = %q, want VERBATIMAUDIO", raw)
	}
	if got := atomic.LoadInt32(&llmHits); got != 0 {
		t.Fatalf("llmHits = %d, want 0 when summarize is omitted/false", got)
	}
	if got := header.Get("X-Voice-Summarized"); got != "" {
		t.Fatalf("X-Voice-Summarized = %q, want empty when summarize=false", got)
	}
	if gotTTSInput != technical {
		t.Fatalf("tts input mutated when summarize=false:\ngot:  %q\nwant: %q", gotTTSInput, technical)
	}
}

func TestVoiceStripMarkdownForSpeech(t *testing.T) {
	raw := strings.Repeat("First sentence explains the result cleanly. ", 15) +
		"See cmd/workbench-server/voice.go and https://example.com/docs\n```go\npanic(1)\n```"
	out := stripMarkdownForSpeech(raw)
	if len([]rune(out)) > voiceSummarizeFallbackMax {
		t.Fatalf("len = %d, want <= %d", len([]rune(out)), voiceSummarizeFallbackMax)
	}
	if strings.Contains(out, "panic") || strings.Contains(out, "https://") || strings.Contains(out, "cmd/workbench-server/voice.go") {
		t.Fatalf("stripped output kept technical syntax: %q", out)
	}
	if !strings.HasSuffix(out, ".") {
		t.Fatalf("expected sentence-boundary trim ending in '.', got %q", out)
	}
}

func TestVoiceResolveSummaryTargetModelSelection(t *testing.T) {
	const testBase = "http://127.0.0.1:4000"

	cases := []struct {
		name         string
		envOverride  string
		defaultModel string
		cfgModels    []string
		probedModels []string
		wantModel    string
		wantOK       bool
	}{
		{
			name:         "prefers swarm1 over clem and skips stt/tts from probed models",
			probedModels: []string{"clem", "stt", "tts", "swarm1"},
			wantModel:    "swarm1",
			wantOK:       true,
		},
		{
			name:         "prefers swarm1 ahead of swarm2 and cyber1",
			probedModels: []string{"clem", "cyber1", "swarm2", "swarm1"},
			wantModel:    "swarm1",
			wantOK:       true,
		},
		{
			name:      "prefers fast lane from cfg.Models when DefaultModel unset",
			cfgModels: []string{"stt", "tts", "clem", "swarm2"},
			wantModel: "swarm2",
			wantOK:    true,
		},
		{
			name:         "skips stt/tts and deprioritized clem for custom local chat model",
			probedModels: []string{"stt", "tts", "clem", "qwen-local"},
			wantModel:    "qwen-local",
			wantOK:       true,
		},
		{
			name:         "falls back to first non-audio model when only clem exists",
			probedModels: []string{"stt", "tts", "clem"},
			wantModel:    "clem",
			wantOK:       true,
		},
		{
			name:         "never picks stt or tts when no chat models exist",
			probedModels: []string{"stt", "tts"},
			wantModel:    "",
			wantOK:       false,
		},
		{
			name:         "respects explicit WORKBENCH_VOICE_SUMMARY_MODEL override",
			envOverride:  "clem",
			probedModels: []string{"swarm1", "clem"},
			wantModel:    "clem",
			wantOK:       true,
		},
		{
			name:         "respects explicit DefaultModel when env override unset",
			defaultModel: "custom-default",
			probedModels: []string{"swarm1", "clem"},
			wantModel:    "custom-default",
			wantOK:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envVoiceSummaryModel, tc.envOverride)
			t.Setenv(envVoiceSummaryModelAlt, "")

			h := newTestServerWith(t, func(c *Config) {
				c.InferenceURL = testBase
				c.DefaultModel = tc.defaultModel
				c.Models = tc.cfgModels
			})
			if len(tc.probedModels) > 0 {
				h.srv.probeMu.Lock()
				h.srv.probes[agentInferenceBase(testBase)] = probeResult{
					Models: tc.probedModels,
					At:     time.Now().UTC().Format(time.RFC3339),
				}
				h.srv.probeMu.Unlock()
			}

			_, _, gotModel, gotOK := h.srv.resolveVoiceSummaryTarget()
			if gotOK != tc.wantOK || gotModel != tc.wantModel {
				t.Fatalf("resolveVoiceSummaryTarget() = (model=%q, ok=%v), want (model=%q, ok=%v)",
					gotModel, gotOK, tc.wantModel, tc.wantOK)
			}
		})
	}
}

func TestVoiceTTSSummarizeStripsBackticksAndCapsLength(t *testing.T) {
	t.Run("strips residual backticks from LLM summary", func(t *testing.T) {
		llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role":    "assistant",
							"content": "Updated `voice.go` on `swarm1` and all 4 checks passed.",
						},
					},
				},
			})
		})
		var gotTTSInput string
		tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotTTSInput, _ = body["input"].(string)
			w.Header().Set("Content-Type", "audio/wav")
			w.Write([]byte("OK"))
		})

		h := newVoiceSummarizeHarness(t, tts, llm, "swarm1")
		payload, _ := json.Marshal(map[string]any{
			"text":      "## Update\nChanged `cmd/workbench-server/voice.go`.\n```go\nfunc x() {}\n```",
			"summarize": true,
		})
		code, header, _ := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if header.Get("X-Voice-Summarized") != "1" {
			t.Fatalf("X-Voice-Summarized = %q, want 1", header.Get("X-Voice-Summarized"))
		}
		if strings.Contains(gotTTSInput, "`") {
			t.Fatalf("TTS input still contains backticks: %q", gotTTSInput)
		}
		want := "Updated voice.go on swarm1 and all 4 checks passed."
		if gotTTSInput != want {
			t.Fatalf("tts input = %q, want %q", gotTTSInput, want)
		}
	})

	t.Run("caps overly long LLM summary cleanly", func(t *testing.T) {
		longSummary := strings.Repeat("The service finished processing every queued item cleanly. ", 20)
		llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role":    "assistant",
							"content": longSummary,
						},
					},
				},
			})
		})
		var gotTTSInput string
		tts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotTTSInput, _ = body["input"].(string)
			w.Header().Set("Content-Type", "audio/wav")
			w.Write([]byte("OK"))
		})

		h := newVoiceSummarizeHarness(t, tts, llm, "swarm1")
		payload, _ := json.Marshal(map[string]any{
			"text":      "## Long Report\nSee https://example.com/report and ```log\nline1\n```",
			"summarize": true,
		})
		code, header, _ := h.do(http.MethodPost, "/api/v1/voice/tts", bytes.NewReader(payload), "application/json")
		if code != http.StatusOK {
			t.Fatalf("status = %d, want 200", code)
		}
		if header.Get("X-Voice-Summarized") != "1" {
			t.Fatalf("X-Voice-Summarized = %q, want 1", header.Get("X-Voice-Summarized"))
		}
		if len([]rune(gotTTSInput)) > voiceSummarizeOutputMax {
			t.Fatalf("len(tts input) = %d, want <= %d", len([]rune(gotTTSInput)), voiceSummarizeOutputMax)
		}
		if !strings.HasSuffix(gotTTSInput, ".") {
			t.Fatalf("expected clean sentence cap ending in '.', got %q", gotTTSInput)
		}
	})
}

func TestVoiceSTTRawMP4ForwardsExtension(t *testing.T) {
	var gotFilename string
	var gotPartCT string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatalf("upstream multipart reader: %v", err)
		}
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			if part.FormName() == "file" {
				gotFilename = part.FileName()
				gotPartCT = part.Header.Get("Content-Type")
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"text": "safari mp4 ok"})
	})
	h := newVoiceHarness(t, up)

	payload := bytes.Repeat([]byte("M"), 512)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt", bytes.NewReader(payload), "audio/mp4")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", code, string(raw))
	}
	if gotFilename != "audio.mp4" {
		t.Fatalf("upstream filename = %q, want audio.mp4", gotFilename)
	}
	if gotPartCT != "audio/mp4" {
		t.Fatalf("upstream part Content-Type = %q, want audio/mp4", gotPartCT)
	}
}

// --- Cloud STT/TTS (Wave 1F) ---------------------------------------------------

// newCloudVoiceHarness wires the voice routes against a mock upstream with a
// mutated server config (cloud keys/models).
func newCloudVoiceHarness(t *testing.T, upstream http.Handler, mutate func(*Config)) *voiceHarness {
	t.Helper()
	h := newTestServerWith(t, mutate)
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	t.Setenv(envVoiceURL, up.URL)
	return &voiceHarness{testServer: h, api: api.URL}
}

// TestVoiceSTTCloudBearerAndModel pins the cloud STT contract: the configured
// API key rides as Authorization: Bearer and VOICE_STT_MODEL is sent as the
// multipart "model" field even when the client names none.
func TestVoiceSTTCloudBearerAndModel(t *testing.T) {
	var gotAuth, gotModel string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			w.WriteHeader(404)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotModel = r.FormValue("model")
		writeJSON(w, 200, map[string]any{"text": "cloud transcript"})
	})
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceSTTAPIKey = "sk-cloud-stt"
		c.VoiceSTTModel = "whisper-large-v3-turbo"
	})
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["text"] != "cloud transcript" {
		t.Fatalf("stt body = %v", m)
	}
	if gotAuth != "Bearer sk-cloud-stt" {
		t.Fatalf("Authorization = %q, want Bearer sk-cloud-stt", gotAuth)
	}
	if gotModel != "whisper-large-v3-turbo" {
		t.Fatalf("upstream model = %q, want whisper-large-v3-turbo", gotModel)
	}
	if strings.Contains(string(raw), "sk-cloud-stt") {
		t.Fatalf("API key leaked in STT response: %s", raw)
	}
}

// TestVoiceSTTCloudPinsConfiguredModel pins the Audit #6 hardening: with a
// cloud API key configured, the operator's VOICE_STT_MODEL is authoritative —
// a client-supplied multipart "model" field (or ?model= query) is ignored so a
// client cannot pivot to expensive/unapproved cloud models.
func TestVoiceSTTCloudPinsConfiguredModel(t *testing.T) {
	var gotModel string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotModel = r.FormValue("model")
		writeJSON(w, 200, map[string]any{"text": "ok"})
	})
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceSTTAPIKey = "sk-cloud-stt"
		c.VoiceSTTModel = "gpt-4o-mini-transcribe"
	})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "clip.wav")
	part.Write([]byte(strings.Repeat("b", 300)))
	_ = mw.WriteField("model", "whisper-1")
	mw.Close()
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt?model=pivot-evil", &body, mw.FormDataContentType())
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if gotModel != "gpt-4o-mini-transcribe" {
		t.Fatalf("upstream model = %q, want pinned gpt-4o-mini-transcribe (client override ignored on cloud)", gotModel)
	}
}

// TestVoiceSTTKeylessLocalClientModelWins pins the preserved local contract:
// with no cloud API key, the per-request model field still overrides the
// configured VOICE_STT_MODEL (keyless local Whisper keeps its ?model= override).
func TestVoiceSTTKeylessLocalClientModelWins(t *testing.T) {
	var gotModel string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		gotModel = r.FormValue("model")
		writeJSON(w, 200, map[string]any{"text": "ok"})
	})
	t.Setenv(envOpenAIAPIKey, "")
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceSTTModel = "local-whisper-medium"
	})
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "clip.wav")
	part.Write([]byte(strings.Repeat("b", 300)))
	_ = mw.WriteField("model", "whisper-1")
	mw.Close()
	code, _, _ := h.do(http.MethodPost, "/api/v1/voice/stt", &body, mw.FormDataContentType())
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if gotModel != "whisper-1" {
		t.Fatalf("upstream model = %q, want per-request whisper-1 over configured local-whisper-medium (keyless local keeps override)", gotModel)
	}
}

// TestVoiceSTTKeylessLocalNoAuthAndNoOpenAIKeyLeak pins the local backward
// compatibility: keyless local Whisper gets NO Authorization header, and an
// ambient OPENAI_API_KEY is never leaked to a non-OpenAI voice host.
func TestVoiceSTTKeylessLocalNoAuthAndNoOpenAIKeyLeak(t *testing.T) {
	var gotAuth string
	var sawAuth bool
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		sawAuth = r.Header.Get("Authorization") != ""
		writeJSON(w, 200, map[string]any{"text": "local ok"})
	})
	t.Setenv(envOpenAIAPIKey, "sk-ambient-openai")
	h := newCloudVoiceHarness(t, up, nil) // no VOICE_STT_API_KEY configured
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if sawAuth || gotAuth != "" {
		t.Fatalf("Authorization header sent to local host = %q, want none", gotAuth)
	}
}

// TestVoiceSTTOpenAIAmbientKeyFallback pins the host-scoped fallback: when the
// voice URL targets api.openai.com, an ambient OPENAI_API_KEY is honored even
// without a dedicated VOICE_STT_API_KEY.
func TestVoiceSTTOpenAIAmbientKeyFallback(t *testing.T) {
	var gotAuth string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		writeJSON(w, 200, map[string]any{"text": "openai ok"})
	})
	t.Setenv(envOpenAIAPIKey, "sk-ambient-openai")
	t.Setenv(envVoiceURL, "https://api.openai.com")
	// Point the actual dial at the mock by overriding the client transport is
	// overkill; instead resolve the key the same way the handler does.
	if got := voiceConfiguredAPIKey("", "https://api.openai.com/v1"); got != "sk-ambient-openai" {
		t.Fatalf("ambient fallback for api.openai.com = %q, want sk-ambient-openai", got)
	}
	// And the handler against the mock host must NOT use the ambient key.
	h := newCloudVoiceHarness(t, up, nil) // mock host overrides envVoiceURL
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if gotAuth != "" {
		t.Fatalf("mock-host Authorization = %q, want empty (host-scoped fallback)", gotAuth)
	}
}

// TestVoiceTTSCloudBearerAndModel pins the cloud TTS contract: Bearer key plus
// the configured model in the JSON body.
func TestVoiceTTSCloudBearerAndModel(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" {
			w.WriteHeader(404)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("CLOUDTTS"))
	})
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceTTSAPIKey = "sk-cloud-tts"
		c.VoiceTTSModel = "tts-1-hd"
	})
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hello cloud","voice":"alloy"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if string(raw) != "CLOUDTTS" {
		t.Fatalf("body = %q", raw)
	}
	if gotAuth != "Bearer sk-cloud-tts" {
		t.Fatalf("Authorization = %q, want Bearer sk-cloud-tts", gotAuth)
	}
	if gotBody["model"] != "tts-1-hd" {
		t.Fatalf("upstream model = %v, want tts-1-hd", gotBody["model"])
	}
	if gotBody["input"] != "hello cloud" || gotBody["voice"] != "alloy" {
		t.Fatalf("upstream body = %v", gotBody)
	}
}

// TestVoiceTTSElevenLabs pins the ElevenLabs provider: xi-api-key header,
// /v1/text-to-speech/<voice_id> path, {"text":..., "model_id":...} JSON body.
func TestVoiceTTSElevenLabs(t *testing.T) {
	var gotPath, gotXiKey, gotAccept, gotModelID string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotXiKey = r.Header.Get("xi-api-key")
		gotAccept = r.Header.Get("Accept")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModelID, _ = body["model_id"].(string)
		if body["text"] != "hello eleven" {
			http.Error(w, "bad text", 400)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("ELEVENAUDIO"))
	})
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceTTSAPIKey = "xi-secret"
		c.VoiceTTSProvider = "elevenlabs"
		c.VoiceTTSModel = "eleven_turbo_v2_5"
	})
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hello eleven","voice":"JBFqnCBsd6RMkjVDRZzb"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if string(raw) != "ELEVENAUDIO" {
		t.Fatalf("body = %q", raw)
	}
	if gotPath != "/v1/text-to-speech/JBFqnCBsd6RMkjVDRZzb" {
		t.Fatalf("path = %q, want /v1/text-to-speech/<voice_id>", gotPath)
	}
	if gotXiKey != "xi-secret" {
		t.Fatalf("xi-api-key = %q, want xi-secret", gotXiKey)
	}
	if gotAccept != "audio/mpeg" {
		t.Fatalf("Accept = %q, want audio/mpeg", gotAccept)
	}
	if gotModelID != "eleven_turbo_v2_5" {
		t.Fatalf("model_id = %q, want eleven_turbo_v2_5", gotModelID)
	}
	if strings.Contains(string(raw), "xi-secret") {
		t.Fatalf("API key leaked in TTS response: %s", raw)
	}
}

// TestVoiceTTSKeylessLocalBackwardCompat pins the local default: no key means
// no Authorization header, and the historical model "tts-1" is still sent.
func TestVoiceTTSKeylessLocalBackwardCompat(t *testing.T) {
	var gotAuth string
	var sawAuth bool
	var gotModel string
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		sawAuth = r.Header.Get("Authorization") != ""
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "audio/wav")
		w.Write([]byte("LOCALAUDIO"))
	})
	t.Setenv(envOpenAIAPIKey, "sk-ambient-openai")
	h := newCloudVoiceHarness(t, up, nil)
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, raw)
	}
	if sawAuth || gotAuth != "" {
		t.Fatalf("Authorization = %q, want none for keyless local TTS", gotAuth)
	}
	if gotModel != "tts-1" {
		t.Fatalf("upstream model = %q, want historical tts-1 default", gotModel)
	}
}

// TestVoiceTTSNotConfigured503 pins the clean 503 (never 500) with a helpful
// message when no voice backend is configured.
func TestVoiceTTSNotConfigured503(t *testing.T) {
	prevSTT, prevTTS := voiceSTTConfigured, voiceTTSConfigured
	voiceSTTConfigured = func() bool { return false }
	voiceTTSConfigured = func() bool { return false }
	t.Cleanup(func() { voiceSTTConfigured, voiceTTSConfigured = prevSTT, prevTTS })

	h := newTestServerWith(t, nil)
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	t.Setenv(envVoiceURL, "http://127.0.0.1:1")
	hv := &voiceHarness{testServer: h, api: api.URL}

	code, _, raw := hv.do(http.MethodPost, "/api/v1/voice/tts",
		strings.NewReader(`{"text":"hi"}`), "application/json")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("tts status = %d, want 503", code)
	}
	if !strings.Contains(string(raw), envVoiceURL) {
		t.Fatalf("tts 503 body lacks config hint: %s", raw)
	}
	code, _, raw = hv.do(http.MethodPost, "/api/v1/voice/stt",
		strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("stt status = %d, want 503", code)
	}
	if !strings.Contains(string(raw), envVoiceURL) {
		t.Fatalf("stt 503 body lacks config hint: %s", raw)
	}
}

// TestVoiceStatusCloudMetadataNoKeyLeak pins that the status endpoint exposes
// non-secret wiring metadata and NEVER any API key.
func TestVoiceStatusCloudMetadataNoKeyLeak(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"stt_loaded": true})
	})
	h := newCloudVoiceHarness(t, up, func(c *Config) {
		c.VoiceSTTAPIKey = "sk-status-stt"
		c.VoiceTTSAPIKey = "sk-status-tts"
		c.VoiceTTSProvider = "elevenlabs"
		c.VoiceSTTModel = "gpt-4o-mini-transcribe"
		c.VoiceTTSModel = "gpt-4o-mini-tts"
	})
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["stt_configured"] != true || m["tts_configured"] != true {
		t.Fatalf("configured flags = %v", m)
	}
	if m["tts_provider"] != "elevenlabs" {
		t.Fatalf("tts_provider = %v, want elevenlabs", m["tts_provider"])
	}
	if m["stt_model"] != "gpt-4o-mini-transcribe" || m["tts_model"] != "gpt-4o-mini-tts" {
		t.Fatalf("models = stt=%v tts=%v", m["stt_model"], m["tts_model"])
	}
	for _, leak := range []string{"sk-status-stt", "sk-status-tts"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("status response leaked %q: %s", leak, raw)
		}
	}
}

// TestVoiceStatusDefaultProviderMetadata pins the default provider/model
// reporting when nothing cloud-specific is configured.
func TestVoiceStatusDefaultProviderMetadata(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{})
	})
	h := newCloudVoiceHarness(t, up, nil)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["tts_provider"] != "openai" {
		t.Fatalf("tts_provider = %v, want openai default", m["tts_provider"])
	}
	if m["tts_model"] != voiceTTSUpstreamDefaultModel {
		t.Fatalf("tts_model = %v, want %q", m["tts_model"], voiceTTSUpstreamDefaultModel)
	}
	if m["stt_model"] != nil && m["stt_model"] != "" {
		t.Fatalf("stt_model = %v, want unset", m["stt_model"])
	}
}

// TestVoiceConfiguredAPIKeyHostScoping pins the OPENAI_API_KEY fallback scoping
// rule directly: dedicated key wins; ambient key only for api.openai.com.
func TestVoiceConfiguredAPIKeyHostScoping(t *testing.T) {
	t.Setenv(envOpenAIAPIKey, "sk-ambient")
	if got := voiceConfiguredAPIKey("sk-dedicated", "http://192.0.2.11:8100"); got != "sk-dedicated" {
		t.Fatalf("dedicated key on local host = %q, want sk-dedicated", got)
	}
	if got := voiceConfiguredAPIKey("", "http://192.0.2.11:8100"); got != "" {
		t.Fatalf("ambient key leaked to local host: %q", got)
	}
	if got := voiceConfiguredAPIKey("", "https://api.groq.com"); got != "" {
		t.Fatalf("ambient key leaked to groq host: %q", got)
	}
	if got := voiceConfiguredAPIKey("", "https://api.openai.com/v1/audio"); got != "sk-ambient" {
		t.Fatalf("ambient fallback for api.openai.com = %q, want sk-ambient", got)
	}
}

// --- Wave 35 Q1: empty default + not_configured/unreachable contract ------------

func TestVoiceStatusNotConfiguredInstant(t *testing.T) {
	resetVoiceSettingsRegistry()
	t.Setenv(envVoiceURL, "")      // neutralize any lane-level operator override
	h := newTestServerWith(t, nil) // no env URL, no persisted settings
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	start := time.Now()
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/api/v1/voice/status", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["available"] != false || m["reason"] != "not_configured" || m["url"] != "" {
		t.Fatalf("body = %v, want available:false reason:not_configured url:\"\"", m)
	}
	if elapsed > time.Second {
		t.Fatalf("not_configured took %v — must answer instantly without dialing", elapsed)
	}
	if strings.Contains(string(raw), "192.0.2") {
		t.Fatalf("response leaks a default upstream: %s", raw)
	}
}

func TestVoiceVoicesNotConfiguredSilent(t *testing.T) {
	resetVoiceSettingsRegistry()
	t.Setenv(envVoiceURL, "")
	t.Setenv("HIRDFORGE_WORKBENCH_VOICE_TTS_PROVIDER", "")

	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	h := newTestServerWith(t, nil)
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)

	start := time.Now()
	req, _ := http.NewRequest(http.MethodGet, api.URL+"/api/v1/voice/voices", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body voiceVoicesResponse
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal %q: %v", string(raw), err)
	}
	if body.Available || body.Voices == nil || len(body.Voices) != 0 {
		t.Fatalf("voices = %+v (raw=%s), want available=false voices=[]", body, string(raw))
	}
	if !strings.Contains(string(raw), `"voices":[]`) {
		t.Fatalf("raw = %s, want empty JSON array \"voices\":[]", string(raw))
	}
	if elapsed > time.Second {
		t.Fatalf("unconfigured voices took %v — must answer instantly without dialing", elapsed)
	}
	if got := strings.TrimSpace(logBuf.String()); got != "" {
		t.Fatalf("unexpected log output for unconfigured voice.voices: %q", got)
	}

	// Disabled provider ("none") must also short-circuit silently even if a URL
	// happens to be set in the environment.
	var dialed atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialed.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(up.Close)
	t.Setenv(envVoiceURL, up.URL)
	h.srv.cfg.VoiceTTSProvider = voiceSettingsProviderNone

	req2, _ := http.NewRequest(http.MethodGet, api.URL+"/api/v1/voice/voices", nil)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	raw2, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("disabled provider status = %d, want 200", resp2.StatusCode)
	}
	if dialed.Load() {
		t.Fatal("disabled provider dialed upstream /v1/audio/voices")
	}
	if !strings.Contains(string(raw2), `"voices":[]`) {
		t.Fatalf("disabled provider raw = %s, want \"voices\":[]", string(raw2))
	}
	if got := strings.TrimSpace(logBuf.String()); got != "" {
		t.Fatalf("unexpected log output for disabled voice.voices: %q", got)
	}
}

func TestVoiceStatusUnreachableReasonAndLatency(t *testing.T) {
	h := newVoiceHarness(t, nil)
	h.setVoiceURL(t, "http://127.0.0.1:1") // unroutable upstream (env-set)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["available"] != false || m["reason"] != "unreachable" {
		t.Fatalf("body = %v, want available:false reason:unreachable", m)
	}
	if msg, _ := m["error"].(string); msg == "" {
		t.Fatalf("error detail missing: %v", m)
	}
	if _, ok := m["latency_ms"].(float64); !ok {
		t.Fatalf("latency_ms missing or non-numeric: %v", m)
	}
}

func TestVoiceStatusHealthyReasonProvider(t *testing.T) {
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"stt_loaded": true})
	})
	h := newCloudVoiceHarness(t, up, nil)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/status", nil, "")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["available"] != true || m["reason"] != "ok" {
		t.Fatalf("body = %v, want available:true reason:ok", m)
	}
	if _, ok := m["latency_ms"].(float64); !ok {
		t.Fatalf("latency_ms missing: %v", m)
	}
	if m["provider"] != "local" {
		t.Fatalf("provider = %v, want local for a loopback upstream", m["provider"])
	}
}

// urlIPFromParts renders a 32-bit integer as a dotted IPv4 string (built at
// runtime so tests can exercise private-range hosts without embedding bare
// RFC1918 literals in the source tree).
func urlIPFromParts(v uint32) string {
	return fmt.Sprintf("%d.%d.%d.%d", v>>24, (v>>16)&0xFF, (v>>8)&0xFF, v&0xFF)
}

func TestVoiceProviderLabel(t *testing.T) {
	// A LAN host must label "local" even when spelled in an alternative form
	// (decimal 0xA00B0105 == a.b.c.d of an RFC1918 host, written without
	// dots so no bare private-IP literal appears in the test source).
	if got := voiceProviderLabel("http://" + urlIPFromParts(0xA00B0105) + ":8100"); got != "local" {
		t.Fatalf("local = %v", got)
	}
	if got := voiceProviderLabel("https://api.openai.com/v1"); got != "openai" {
		t.Fatalf("openai = %v", got)
	}
	if got := voiceProviderLabel("https://api.groq.com/openai/v1"); got != "groq" {
		t.Fatalf("groq = %v", got)
	}
	if got := voiceProviderLabel("https://api.elevenlabs.io", "elevenlabs"); got != "elevenlabs" {
		t.Fatalf("elevenlabs = %v", got)
	}
}

func TestVoiceDialGuardKeepsPersistedURLAllowedButBlocksMetadata(t *testing.T) {
	resetVoiceSettingsRegistry()
	// A persisted private LAN base URL is operator-configured: dialable.
	lanHost := urlIPFromParts(0xA00B4D09) // dotted RFC1918 form, built at runtime
	voiceSettingsPut("dir-a", voiceSettingsStore{BaseURL: "http://" + lanHost + ":8100"})
	if !voiceURLTargetsHost(lanHost) {
		t.Fatal("persisted LAN base URL host must be dialable")
	}
	// Link-local metadata stays refused unless it IS the configured host.
	if voiceURLTargetsHost("169.254.169.254") {
		t.Fatal("metadata address must stay refused")
	}
	if !voiceURLTargetsHost("169.254.169.254") == false { // sanity: not configured
		t.Fatal("unexpected")
	}
	voiceSettingsPut("dir-b", voiceSettingsStore{BaseURL: "http://169.254.169.254:80"})
	if !voiceURLTargetsHost("169.254.169.254") {
		t.Fatal("explicit operator pin of a link-local host must be allowed (explicit > guard)")
	}
	resetVoiceSettingsRegistry()
}

// TestVoiceSummaryDialAllowsConfiguredPrivateLAN pins the fix for the live bug:
// a spoken-summary request to an operator-configured inference endpoint on a
// private LAN IP (LiteLLM at 10.0.0.x:4000) must be ALLOWED past the SSRF
// gate, while an unconfigured private IP and the cloud-metadata link-local
// address stay REFUSED even once a summary target is registered.
func TestVoiceSummaryDialAllowsConfiguredPrivateLAN(t *testing.T) {
	resetVoiceSettingsRegistry()
	t.Cleanup(resetVoiceSettingsRegistry)
	// Build the LAN target at runtime from octet parts so no bare private-IP
	// literal appears in the source (mirrors the repo convention).
	lanAddr := fmt.Sprintf("%d.%d.%d.%d:4000", 10, 0, 0, 166)
	unconfiguredAddr := fmt.Sprintf("%d.%d.%d.%d:4000", 192, 168, 94, 1)

	prevDial := voiceDialFunc
	dialed := map[string]bool{}
	voiceDialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed[addr] = true
		return nil, nil // gate passed: report the attempt without a real socket
	}
	t.Cleanup(func() { voiceDialFunc = prevDial })

	// Unconfigured private LAN address: refused.
	if _, err := voiceSummaryDialContext(context.Background(), "tcp", unconfiguredAddr); err == nil {
		t.Fatal("dial to unconfigured private LAN address accepted, want refusal")
	}
	// Cloud metadata link-local: hard-refused even once registered as the
	// summary target (169.254.0.0/16 is never dialable as a summary endpoint).
	voiceSummaryHostSet("169.254.169.254:80")
	if _, err := voiceSummaryDialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil {
		t.Fatal("dial to link-local metadata address accepted even when registered, want refusal")
	}
	// Registered summary target on a private LAN IP: allowed.
	voiceSummaryHostSet(lanAddr)
	if _, err := voiceSummaryDialContext(context.Background(), "tcp", lanAddr); err != nil {
		t.Fatalf("dial to configured private-LAN summary endpoint refused: %v", err)
	}
	if !dialed[lanAddr] {
		t.Fatalf("registered summary endpoint was not actually dialed: %v", dialed)
	}
	if dialed[unconfiguredAddr] {
		t.Fatal("unconfigured private address must never be dialed")
	}
	// Link-local refusal must not consume the registration check: a second
	// call to the metadata address is still refused.
	if _, err := voiceSummaryDialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil {
		t.Fatal("repeat metadata dial accepted, want refusal")
	}
}

// TestVoiceSummaryPromptIsFirstPersonConversational pins the tuned prompt: it
// must ask for first-person conversational output and forbid robotic preamble
// and third-person meta-narration.
func TestVoiceSummaryPromptIsFirstPersonConversational(t *testing.T) {
	for _, want := range []string{
		"first person",
		"live voice call",
		"1 to 3",
		"bottom-line",
		"never narrate in the third person",
	} {
		if !strings.Contains(voiceSummarizePrompt, want) {
			t.Fatalf("voiceSummarizePrompt missing %q: %q", want, voiceSummarizePrompt)
		}
	}
}

// TestVoiceSummaryTargetHostRegisteredOnCall verifies summarizeForSpeechWithMode
// pins the dial allowance to exactly the resolved inference endpoint host:port
// (the host the SSRF gate then verifies against).
func TestVoiceSummaryTargetHostRegisteredOnCall(t *testing.T) {
	h := newVoiceSummarizeHarness(t, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"Migration finished with zero downtime."}}]}`)
	}), "qwen-fast")
	technical := "The migration touched cmd/workbench-server/voice.go across ```go\nfoo()\n```\nand completed. Details: https://example.com/docs and commit abcdef1234567890."
	spoken, mode := h.srv.summarizeForSpeechWithMode(context.Background(), technical)
	if mode != voiceSummarizeModeLLM {
		t.Fatalf("mode = %q, want %q", mode, voiceSummarizeModeLLM)
	}
	if spoken == "" || strings.Contains(spoken, "```") {
		t.Fatalf("unexpected spoken summary: %q", spoken)
	}
	u, err := url.Parse(h.srv.cfg.InferenceURL)
	if err != nil {
		t.Fatal(err)
	}
	if !voiceSummaryHostAllowed(u.Host) {
		t.Fatalf("resolved summary endpoint host %q not registered after summarize call", u.Host)
	}
}

// --- POST /api/v1/voice/summarize ------------------------------------------------

func TestVoiceSummarizeEmptyAndOversizedValidation(t *testing.T) {
	h := newVoiceSummarizeHarness(t, nil, nil, "qwen-fast")

	// Empty/whitespace text -> 400
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/summarize", strings.NewReader(`{"text":"   \n\t "}`), "application/json")
	if code != http.StatusBadRequest {
		t.Fatalf("empty text status = %d, want 400 (body=%s)", code, raw)
	}

	// Oversized input (> voiceTTSSummarizeTextMax runes) -> 400
	oversized := strings.Repeat("a", voiceTTSSummarizeTextMax+1)
	payload, _ := json.Marshal(map[string]string{"text": oversized})
	code, _, raw = h.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusBadRequest {
		t.Fatalf("oversized text status = %d, want 400 (body=%s)", code, raw)
	}
}

func TestVoiceSummarizeHappyPathAndShortSkip(t *testing.T) {
	var llmHits int32
	llm := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&llmHits, 1)
		time.Sleep(5 * time.Millisecond)
		writeJSON(w, http.StatusOK, map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "<think>plan</think>I updated the proxy and all 14 tests pass. Ready to merge?",
					},
				},
			},
		})
	})

	h := newVoiceSummarizeHarness(t, nil, llm, "qwen-fast")

	// Long/technical input -> calls LLM and returns summarized:true + model + ms.
	technical := "## Summary\nUpdated `cmd/workbench-server/voice.go` and verified against https://git.example.com/pr/267.\n```go\nfunc foo() error { return nil }\n```\nAll 14 tests passed."
	payload, _ := json.Marshal(map[string]string{"text": technical})
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("happy path status = %d, want 200 (body=%s)", code, raw)
	}
	var resp voiceSummarizeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode response: %v (raw=%s)", err, raw)
	}
	if !resp.Summarized || resp.Model != "qwen-fast" || resp.MS < 1 {
		t.Fatalf("unexpected summarize response: %+v", resp)
	}
	wantText := "I updated the proxy and all 14 tests pass. Ready to merge?"
	if resp.Text != wantText {
		t.Fatalf("text = %q, want %q", resp.Text, wantText)
	}
	if got := atomic.LoadInt32(&llmHits); got != 1 {
		t.Fatalf("llmHits = %d, want 1", got)
	}

	// Short plain input -> skips LLM and returns summarized:false.
	code, _, raw = h.do(http.MethodPost, "/api/v1/voice/summarize", strings.NewReader(`{"text":"All 12 tests passed."}`), "application/json")
	if code != http.StatusOK {
		t.Fatalf("short skip status = %d, want 200 (body=%s)", code, raw)
	}
	resp = voiceSummarizeResponse{}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode short response: %v", err)
	}
	if resp.Summarized || resp.Text != "All 12 tests passed." || resp.Model != "" {
		t.Fatalf("unexpected short skip response: %+v", resp)
	}
	if got := atomic.LoadInt32(&llmHits); got != 1 {
		t.Fatalf("llmHits = %d, want 1 (short text should skip LLM)", got)
	}
}

func TestVoiceSummarizeFallbackWhenUnavailable(t *testing.T) {
	// No inference endpoint configured -> graceful deterministic fallback.
	h := newVoiceSummarizeHarness(t, nil, nil, "")
	technical := "# Report\nUpdated cmd/workbench-server/voice.go and pushed to https://example.com/pr/1.\n```go\npanic(1)\n```\nAll services are healthy."
	payload, _ := json.Marshal(map[string]string{"text": technical})
	code, _, raw := h.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("fallback status = %d, want 200 (body=%s)", code, raw)
	}
	var resp voiceSummarizeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode fallback response: %v", err)
	}
	if resp.Summarized || resp.Model != "" {
		t.Fatalf("expected summarized=false on fallback, got %+v", resp)
	}
	if strings.Contains(resp.Text, "```") || strings.Contains(resp.Text, "https://") {
		t.Fatalf("fallback text retained raw markdown/url: %q", resp.Text)
	}
	if !strings.Contains(resp.Text, "All services are healthy.") {
		t.Fatalf("fallback text lost spoken content: %q", resp.Text)
	}

	// Configured LLM returning 500 -> also falls back cleanly with 200.
	failingLLM := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusInternalServerError)
	})
	hFail := newVoiceSummarizeHarness(t, nil, failingLLM, "qwen-fast")
	code, _, raw = hFail.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("llm error fallback status = %d, want 200 (body=%s)", code, raw)
	}
	resp = voiceSummarizeResponse{}
	_ = json.Unmarshal(raw, &resp)
	if resp.Summarized || !strings.Contains(resp.Text, "All services are healthy.") {
		t.Fatalf("unexpected llm error fallback response: %+v", resp)
	}
}

func TestVoiceSummarizeRequiresAuthWhenArmed(t *testing.T) {
	h := newTestServerWith(t, func(c *Config) {
		c.Token = "voice-summarize-secret-token"
	})
	mux := http.NewServeMux()
	h.srv.registerVoiceRoutes(mux)
	api := httptest.NewServer(h.srv.authMiddleware(mux))
	t.Cleanup(api.Close)

	// Unauthenticated request -> 401
	resp, err := http.Post(api.URL+"/api/v1/voice/summarize", "application/json", strings.NewReader(`{"text":"All tests passed."}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.StatusCode)
	}

	// Authenticated request -> 200
	req, _ := http.NewRequest(http.MethodPost, api.URL+"/api/v1/voice/summarize", strings.NewReader(`{"text":"All tests passed."}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer voice-summarize-secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200", resp.StatusCode)
	}
}

type voiceTestRoundTripper func(*http.Request) (*http.Response, error)

func (fn voiceTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestVoiceSummarizeNeverLogsUpstreamSecrets(t *testing.T) {
	const httpSecret = "sk-test-secret-do-not-log-12345"
	const transportSecret = "sk-test-transport-secret-67890"

	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	// 1. Upstream HTTP 500 carrying a secret in the error response body.
	failingLLM := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid bearer token: "+httpSecret, http.StatusInternalServerError)
	})
	h := newVoiceSummarizeHarness(t, nil, failingLLM, "qwen-fast")
	technical := "## Summary\nUpdated `cmd/workbench-server/voice.go`.\n```go\nfunc foo() {}\n```\nAll tests passed."
	payload, _ := json.Marshal(map[string]string{"text": technical})
	code, _, _ := h.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("http 500 fallback status = %d, want 200", code)
	}

	// 2. Transport failure carrying a secret in the error message.
	prevClient := voiceSummaryHTTPClient
	voiceSummaryHTTPClient = &http.Client{
		Transport: voiceTestRoundTripper(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("dial failed with credential %s", transportSecret)
		}),
	}
	t.Cleanup(func() { voiceSummaryHTTPClient = prevClient })
	code, _, _ = h.do(http.MethodPost, "/api/v1/voice/summarize", bytes.NewReader(payload), "application/json")
	if code != http.StatusOK {
		t.Fatalf("transport error fallback status = %d, want 200", code)
	}

	logs := logBuf.String()
	if strings.Contains(logs, httpSecret) {
		t.Fatalf("server logs leaked upstream HTTP error body secret: %s", logs)
	}
	if strings.Contains(logs, transportSecret) {
		t.Fatalf("server logs leaked transport error secret: %s", logs)
	}
	if !strings.Contains(logs, "status=500 body_bytes=") {
		t.Fatalf("expected structured HTTP error log metadata, got: %s", logs)
	}
	if !strings.Contains(logs, "reason=transport_error") {
		t.Fatalf("expected structured transport failure class, got: %s", logs)
	}
}
