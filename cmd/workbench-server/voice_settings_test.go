package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// voiceSettingsHarness is a server with the full voice route set (including
// /api/v1/voice/config) and NO env voice URL, over a private data dir.
type voiceSettingsHarness struct {
	*voiceHarness
	fk        *fakeKeychain
	client    *http.Client // cookie-aware client for authed PUTs
	csrfToken string       // X-CSRF-Token echoed once a session is attached
}

func newVoiceSettingsHarness(t *testing.T) *voiceSettingsHarness {
	t.Helper()
	resetVoiceSettingsRegistry()
	t.Setenv(envVoiceURL, "") // neutralize lane-level operator overrides
	t.Setenv("HIRDFORGE_WORKBENCH_VOICE_STT_MODEL", "")
	t.Setenv("HIRDFORGE_WORKBENCH_VOICE_TTS_MODEL", "")
	t.Setenv("HIRDFORGE_WORKBENCH_VOICE_TTS_PROVIDER", "")
	for _, k := range []string{envVoiceSTTAPIKey, envVoiceTTSAPIKey} {
		t.Setenv(k, "") // never inherit a lane-level key into has_api_key
	}
	h := newVoiceHarness(t, nil)
	fk := &fakeKeychain{}
	h.srv.keychain = fk
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &voiceSettingsHarness{voiceHarness: h, fk: fk, client: &http.Client{Jar: jar}}
}

func testURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// withAdminVoiceSession flips the harness into multi-user mode with a
// signed-in owner session cookie, so PUT /api/v1/voice/config passes the
// owner/admin gate (single-token tests leave the mode unprovisioned).
func (h *voiceSettingsHarness) withAdminVoiceSession(t *testing.T) {
	t.Helper()
	u, err := h.srv.store.CreateUser(storepkg.User{
		Username:    "voice-admin",
		DisplayName: "Voice Admin",
		Role:        string(auth.RoleOwner),
	})
	if err != nil {
		t.Fatalf("create owner user: %v", err)
	}
	if _, err := h.srv.store.CreateAuthSession(storepkg.AuthSession{
		UserID:    u.ID,
		TokenHash: hashSessionToken("voice-admin-token"),
		CSRFToken: "voice-admin-csrf",
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("create auth session: %v", err)
	}
	h.client.Jar.SetCookies(testURL(t, h.api), []*http.Cookie{{
		Name:  multiUserSessionCookieName,
		Value: "voice-admin-token",
	}})
	h.csrfToken = "voice-admin-csrf"
}

// putConfig sends a PUT /api/v1/voice/config through the session-authed client
// (session cookie + the X-CSRF-Token header the SPA echoes).
func (h *voiceSettingsHarness) putConfig(t *testing.T, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, h.api+"/api/v1/voice/config", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if h.csrfToken != "" {
		req.Header.Set("X-CSRF-Token", h.csrfToken)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.Unmarshal(readAllOrDie(t, resp.Body), &m)
	return resp.StatusCode, m
}

func readAllOrDie(t *testing.T, r io.Reader) []byte {
	t.Helper()
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestVoiceConfigGETNone pins the pristine projection: nothing configured
// reads provider/source "none" with no key flags.
func TestVoiceConfigGETNone(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/config", nil, "")
	if code != http.StatusOK {
		t.Fatalf("config = %d, want 200", code)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["source"] != "none" || m["has_api_key"] != false {
		t.Fatalf("body = %v, want source:none has_api_key:false", m)
	}
	if strings.Contains(string(raw), "sk-") {
		t.Fatalf("config leaked a key-shaped string: %s", raw)
	}
}

// TestVoiceConfigPutGetRoundTrip pins the persisted-settings contract: keys go
// to the sealed store only, the projection shows has_api_key, and the response
// NEVER contains the raw key.
func TestVoiceConfigPutGetRoundTrip(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	stt := "sk-groq-roundtrip"
	tts := "sk-eleven-roundtrip"
	code, m := h.putConfig(t, map[string]any{
		"provider":      "groq",
		"base_url":      "https://api.groq.com/openai/v1",
		"stt_model":     "whisper-large-v3",
		"tts_model":     "playai-tts",
		"default_voice": "Arista",
		"stt_api_key":   stt,
		"tts_api_key":   tts,
	})
	if code != http.StatusOK {
		t.Fatalf("put = %d, want 200", code)
	}
	if m["source"] != "settings" || m["provider"] != "groq" || m["has_api_key"] != true {
		t.Fatalf("put response = %v", m)
	}
	if m["stt_model"] != "whisper-large-v3" || m["tts_model"] != "playai-tts" ||
		m["default_voice"] != "Arista" || m["base_url"] != "https://api.groq.com/openai/v1" {
		t.Fatalf("echo = %v", m)
	}
	// Key material lives in the sealed store, never in any HTTP body.
	if h.fk.m[voiceSettingSTTKeyAccount] != stt || h.fk.m[voiceSettingTTSKeyAccount] != tts {
		t.Fatalf("sealed store = %v", h.fk.m)
	}
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/config", nil, "")
	if code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	if strings.Contains(string(raw), stt) || strings.Contains(string(raw), tts) {
		t.Fatalf("GET leaked a raw API key: %s", raw)
	}
}

// TestVoiceConfigEnvOverrideReportsSource pins precedence: the env URL wins
// and the projection honestly reports source "env".
func TestVoiceConfigEnvOverrideReportsSource(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	_, _ = h.putConfig(t, map[string]any{"provider": "local", "base_url": "http://198.51.100.2:8100"})
	t.Setenv(envVoiceURL, "http://198.51.100.9:8100")
	code, _, raw := h.do(http.MethodGet, "/api/v1/voice/config", nil, "")
	if code != http.StatusOK {
		t.Fatalf("get = %d", code)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["source"] != "env" {
		t.Fatalf("source = %v, want env", m["source"])
	}
	if got := h.srv.voiceEffectiveURL(); got != "http://198.51.100.9:8100" {
		t.Fatalf("effective URL = %v, want env override", got)
	}
}

// TestVoiceConfigPutInvalidProvider pins the 400 on an unknown provider.
func TestVoiceConfigPutInvalidProvider(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	code, _ := h.putConfig(t, map[string]any{"provider": "anthropic"})
	if code != http.StatusBadRequest {
		t.Fatalf("put = %d, want 400", code)
	}
}

// TestVoiceConfigPutRefusesWhenSealedStoreUnavailable pins the clean refusal:
// a dead secret store must never fall back to plaintext persistence.
func TestVoiceConfigPutRefusesWhenSealedStoreUnavailable(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	h.fk.setErr = errors.New("no secret service")
	code, _ := h.putConfig(t, map[string]any{"provider": "openai", "stt_api_key": "sk-never"})
	if code == http.StatusOK {
		t.Fatal("put succeeded despite dead secret store — must refuse")
	}
	if _, ok := voiceSettingsGet(h.srv.dataDir); ok {
		t.Fatal("settings persisted despite refused secret storage")
	}
}

// TestVoiceConfigPutInvalidatesStatusCache pins that a persisted change drops
// the probe cache so the next status re-probes.
func TestVoiceConfigPutInvalidatesStatusCache(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	// Prime the cache with a result.
	h.srv.voiceStatus.mu.Lock()
	h.srv.voiceStatus.fetchedAt = time.Now().Add(-time.Second)
	h.srv.voiceStatus.result = voiceStatusResult{Available: true, URL: "http://old"}
	h.srv.voiceStatus.mu.Unlock()
	_, _ = h.putConfig(t, map[string]any{"provider": "local", "base_url": "http://198.51.100.5:8100"})
	h.srv.voiceStatus.mu.Lock()
	fresh := h.srv.voiceStatus.fetchedAt.IsZero() && h.srv.voiceStatus.result.Available == false
	h.srv.voiceStatus.mu.Unlock()
	if !fresh {
		t.Fatal("status cache not invalidated after PUT")
	}
}

// TestVoiceConfigClearKey pins the empty-string clear semantics.
func TestVoiceConfigClearKey(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	h.withAdminVoiceSession(t)
	stored := "sk-clear-me"
	_, _ = h.putConfig(t, map[string]any{"provider": "groq", "stt_api_key": stored})
	if h.fk.m[voiceSettingSTTKeyAccount] != stored {
		t.Fatal("key not stored")
	}
	_, _ = h.putConfig(t, map[string]any{"provider": "groq", "stt_api_key": ""})
	if _, ok := h.fk.m[voiceSettingSTTKeyAccount]; ok {
		t.Fatal("empty string must clear the stored key")
	}
}

// TestVoiceConfigPutRequiresOwnerInMultiUser pins that a signed-in viewer is
// refused while multi-user accounts exist.
func TestVoiceConfigPutRequiresOwnerInMultiUser(t *testing.T) {
	h := newVoiceSettingsHarness(t)
	u, err := h.srv.store.CreateUser(storepkg.User{
		Username: "voice-viewer",
		Role:     string(auth.RoleViewer),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.store.CreateAuthSession(storepkg.AuthSession{
		UserID:    u.ID,
		TokenHash: hashSessionToken("voice-viewer-token"),
		CSRFToken: "voice-viewer-csrf",
		ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	h.client.Jar.SetCookies(testURL(t, h.api), []*http.Cookie{{
		Name:  multiUserSessionCookieName,
		Value: "voice-viewer-token",
	}})
	code, _ := h.putConfig(t, map[string]any{"provider": "local"})
	if code != http.StatusForbidden {
		t.Fatalf("viewer put = %d, want 403", code)
	}
}
