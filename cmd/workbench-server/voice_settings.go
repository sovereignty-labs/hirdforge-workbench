package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
)

// --- persisted Voice Settings (Wave 35 track Q1) ------------------------------------
//
// Owners/admins can point the voice stack at their own backend (local
// Whisper+Kokoro/Speaches, Groq, OpenAI, ElevenLabs) from the web UI. The
// non-secret settings persist in this process's store (keyed by data dir) and
// API keys go through the Server keychain seam (OS Secret Service / sealed
// file) — never plaintext on disk, never echoed back. The env vars remain the
// fallback and the precedence is: env override > persisted settings > none.
// Every response marks its `source` ("env", "settings", or "none") so the UI
// can never misreport where the effective config came from.

// voiceSettingsStore is the persisted, non-secret half of the voice config.
// API keys are NEVER part of this struct: they live in the keychain under the
// voiceSettingKeyKeyAccount / voiceSettingTTSKeyKeyAccount accounts.
type voiceSettingsStore struct {
	Provider     string `json:"provider"` // local | openai | groq | elevenlabs | ""
	BaseURL      string `json:"base_url,omitempty"`
	STTModel     string `json:"stt_model,omitempty"`
	TTSModel     string `json:"tts_model,omitempty"`
	DefaultVoice string `json:"default_voice,omitempty"`
	// HasSTTKey/HasTTSKey are keychain-presence flags for the UI only; the
	// key material itself never leaves the keychain.
	HasSTTKey bool `json:"has_stt_key"`
	HasTTSKey bool `json:"has_tts_key"`
}

const (
	voiceSettingsProviderLocal      = "local"
	voiceSettingsProviderOpenAI     = "openai"
	voiceSettingsProviderGroq       = "groq"
	voiceSettingsProviderElevenLabs = "elevenlabs"
	voiceSettingsProviderNone       = "none"

	voiceSettingSTTKeyAccount = "voice-stt-api-key"
	voiceSettingTTSKeyAccount = "voice-tts-api-key"
)

// voiceSettingsAll is the per-process settings registry keyed by data dir: a
// server may host several data dirs in tests, and each carries its own
// persisted voice settings. Tests reset the registry via
// resetVoiceSettingsRegistry.
var voiceSettingsAll = func() map[string]voiceSettingsStore {
	voiceSettingsRegistryMu.Lock()
	defer voiceSettingsRegistryMu.Unlock()
	return voiceSettingsRegistry
}

var (
	voiceSettingsRegistryMu sync.Mutex
	voiceSettingsRegistry   = map[string]voiceSettingsStore{}
)

func voiceSettingsGet(dataDir string) (voiceSettingsStore, bool) {
	voiceSettingsRegistryMu.Lock()
	defer voiceSettingsRegistryMu.Unlock()
	st, ok := voiceSettingsRegistry[dataDir]
	return st, ok
}

func voiceSettingsPut(dataDir string, st voiceSettingsStore) {
	voiceSettingsRegistryMu.Lock()
	defer voiceSettingsRegistryMu.Unlock()
	voiceSettingsRegistry[dataDir] = st
}

// resetVoiceSettingsRegistry empties the registry (test isolation helper).
func resetVoiceSettingsRegistry() {
	voiceSettingsRegistryMu.Lock()
	defer voiceSettingsRegistryMu.Unlock()
	voiceSettingsRegistry = map[string]voiceSettingsStore{}
}

// --- effective-config resolution (voice.go consumes these) --------------------------

// voicePersistedBaseURL returns the persisted base URL (if any) for the
// server's data dir.
func (s *Server) voicePersistedBaseURL() string {
	st, ok := voiceSettingsGet(s.dataDir)
	if !ok {
		return ""
	}
	return strings.TrimSpace(st.BaseURL)
}

// voiceEffectiveURL is the voice upstream the server will actually dial: the
// env override wins, else the persisted Voice Settings base URL, else the
// (empty) built-in default.
func (s *Server) voiceEffectiveURL() string {
	if u := strings.TrimSpace(os.Getenv(envVoiceURL)); u != "" {
		return strings.TrimRight(u, "/")
	}
	if u := s.voicePersistedBaseURL(); u != "" {
		return strings.TrimRight(u, "/")
	}
	return voiceURLDefault
}

func (s *Server) voiceSTTAPIKeyResolved() string {
	if k := strings.TrimSpace(s.cfg.VoiceSTTAPIKey); k != "" {
		return k
	}
	return s.voiceKeychainSecret(voiceSettingSTTKeyAccount)
}

func (s *Server) voiceTTSAPIKeyResolved() string {
	if k := strings.TrimSpace(s.cfg.VoiceTTSAPIKey); k != "" {
		return k
	}
	return s.voiceKeychainSecret(voiceSettingTTSKeyAccount)
}

func (s *Server) voiceSTTModel() string {
	if m := strings.TrimSpace(s.cfg.VoiceSTTModel); m != "" {
		return m
	}
	st, _ := voiceSettingsGet(s.dataDir)
	return st.STTModel
}

func (s *Server) voiceTTSModel() string {
	if m := strings.TrimSpace(s.cfg.VoiceTTSModel); m != "" {
		return m
	}
	st, _ := voiceSettingsGet(s.dataDir)
	return st.TTSModel
}

func (s *Server) voiceTTSProvider() string {
	if p := strings.TrimSpace(s.cfg.VoiceTTSProvider); p != "" {
		return p
	}
	st, _ := voiceSettingsGet(s.dataDir)
	return st.Provider
}

// voiceKeychainSecret reads one voice keychain account, mapping "absent" to
// "" and any other failure to "" as well (a dead keychain degrades to "no
// key", never a crash; writes refuse cleanly — see handleVoiceConfigPut).
func (s *Server) voiceKeychainSecret(account string) string {
	if s.keychain == nil {
		return ""
	}
	v, err := s.keychain.Get(account)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

func (s *Server) voiceHasSTTKey() bool {
	if strings.TrimSpace(s.cfg.VoiceSTTAPIKey) != "" {
		return true
	}
	return s.voiceKeychainSecret(voiceSettingSTTKeyAccount) != ""
}

func (s *Server) voiceHasTTSKey() bool {
	if strings.TrimSpace(s.cfg.VoiceTTSAPIKey) != "" {
		return true
	}
	return s.voiceKeychainSecret(voiceSettingTTSKeyAccount) != ""
}

// --- routes ---------------------------------------------------------------------------

// registerVoiceSettingsRoutes wires the persisted-config endpoints. Called
// from registerVoiceRoutes (voice.go) so server.go stays untouched.
func (s *Server) registerVoiceSettingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/voice/config", s.handleVoiceConfigGet)
	mux.HandleFunc("PUT /api/v1/voice/config", s.handleVoiceConfigPut)
}

// voiceConfigView is the never-secret projection of the effective voice
// config. has_api_key is true when EITHER leg carries a usable key (env or
// keychain); the raw key material is never serialized.
type voiceConfigView struct {
	Provider     string `json:"provider"`
	BaseURL      string `json:"base_url"`
	STTModel     string `json:"stt_model"`
	TTSModel     string `json:"tts_model"`
	DefaultVoice string `json:"default_voice"`
	HasAPIKey    bool   `json:"has_api_key"`
	HasSTTKey    bool   `json:"has_stt_key"`
	HasTTSKey    bool   `json:"has_tts_key"`
	Source       string `json:"source"` // env | settings | none
}

func (s *Server) voiceConfigView() voiceConfigView {
	st, hasSettings := voiceSettingsGet(s.dataDir)
	view := voiceConfigView{
		Provider:     strings.ToLower(strings.TrimSpace(st.Provider)),
		BaseURL:      strings.TrimSpace(st.BaseURL),
		STTModel:     strings.TrimSpace(st.STTModel),
		TTSModel:     strings.TrimSpace(st.TTSModel),
		DefaultVoice: strings.TrimSpace(st.DefaultVoice),
		HasSTTKey:    s.voiceHasSTTKey(),
		HasTTSKey:    s.voiceHasTTSKey(),
	}
	view.HasAPIKey = view.HasSTTKey || view.HasTTSKey
	// "env" is reported only when the env posture is actually in play: a voice
	// URL override or a non-empty model/provider override. t.Setenv(k, "")
	// leaves the var present-but-empty, which must NOT read as an env source;
	// env keys fold into the has_api_key flags only.
	envURL := strings.TrimSpace(os.Getenv(envVoiceURL))
	envSTTModel := strings.TrimSpace(s.cfg.VoiceSTTModel)
	envTTSModel := strings.TrimSpace(s.cfg.VoiceTTSModel)
	envProvider := strings.TrimSpace(s.cfg.VoiceTTSProvider)
	if envURL != "" || envSTTModel != "" || envTTSModel != "" || envProvider != "" {
		view.Source = "env"
		if envSTTModel != "" {
			view.STTModel = envSTTModel
		}
		if envTTSModel != "" {
			view.TTSModel = envTTSModel
		}
		if envProvider != "" {
			view.Provider = strings.ToLower(envProvider)
		}
		return view
	}
	if hasSettings && (view.BaseURL != "" || view.Provider != "") {
		view.Source = "settings"
		return view
	}
	view.Source = "none"
	return view
}

func (s *Server) handleVoiceConfigGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.voiceConfigView())
}

// voiceConfigPutRequest is the PUT body. The sentinel "*" in either key field
// means "keep the stored key"; "" clears it; anything else replaces it.
type voiceConfigPutRequest struct {
	Provider     string  `json:"provider"`
	BaseURL      string  `json:"base_url"`
	STTModel     string  `json:"stt_model"`
	TTSModel     string  `json:"tts_model"`
	DefaultVoice string  `json:"default_voice"`
	STTAPIKey    *string `json:"stt_api_key"`
	TTSAPIKey    *string `json:"tts_api_key"`
}

// requireVoiceConfigWriter gates voice settings writes. When multi-user auth
// is ENABLED (at least one user account exists), the caller must be a signed-in
// owner/admin session; with no users provisioned yet (fresh single-token /
// loopback install) the legacy bearer auth already proved identity.
func (s *Server) requireVoiceConfigWriter(w http.ResponseWriter, r *http.Request) bool {
	if s.multiUsersEnabled() {
		_, u, ok := s.multiUserPrincipal(w, r)
		if !ok {
			return false
		}
		role, err := auth.ParseRole(u.Role)
		if err != nil || !role.CanManageServerConfig() {
			mapAPIError(w, errForbidden("voice settings require an owner or admin session"))
			return false
		}
		return true
	}
	return true // single-token mode: the bearer auth already proved identity
}

func (s *Server) handleVoiceConfigPut(w http.ResponseWriter, r *http.Request) {
	if !s.requireVoiceConfigWriter(w, r) {
		return
	}
	var req voiceConfigPutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body"))
		return
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	switch provider {
	case "", voiceSettingsProviderLocal, voiceSettingsProviderOpenAI,
		voiceSettingsProviderGroq, voiceSettingsProviderElevenLabs:
	default:
		mapAPIError(w, errInvalid("provider must be one of: local, openai, groq, elevenlabs"))
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL != "" {
		if err := validateVoiceBaseURL(baseURL); err != nil {
			mapAPIError(w, errInvalid("base_url: "+err.Error()))
			return
		}
	}
	st := voiceSettingsStore{
		Provider:     provider,
		BaseURL:      baseURL,
		STTModel:     strings.TrimSpace(req.STTModel),
		TTSModel:     strings.TrimSpace(req.TTSModel),
		DefaultVoice: strings.TrimSpace(req.DefaultVoice),
	}
	// Key handling: nil/absent = keep, "" = clear, "*" = keep (UI sends the
	// placeholder), anything else = replace. Replacement keys go through the
	// keychain; when it is unavailable the write refuses cleanly (400) instead
	// of storing plaintext.
	if req.STTAPIKey != nil {
		v := strings.TrimSpace(*req.STTAPIKey)
		if v == "*" {
			// keep the stored key
		} else if v == "" {
			if err := s.voiceKeychainDelete(voiceSettingSTTKeyAccount); err != nil {
				mapAPIError(w, errInvalid("clearing the STT API key failed: "+err.Error()))
				return
			}
		} else {
			if err := s.voiceKeychainSet(voiceSettingSTTKeyAccount, v); err != nil {
				mapAPIError(w, errInvalid("secret storage unavailable: "+err.Error()))
				return
			}
		}
	}
	if req.TTSAPIKey != nil {
		v := strings.TrimSpace(*req.TTSAPIKey)
		if v == "*" {
			// keep the stored key
		} else if v == "" {
			if err := s.voiceKeychainDelete(voiceSettingTTSKeyAccount); err != nil {
				mapAPIError(w, errInvalid("clearing the TTS API key failed: "+err.Error()))
				return
			}
		} else {
			if err := s.voiceKeychainSet(voiceSettingTTSKeyAccount, v); err != nil {
				mapAPIError(w, errInvalid("secret storage unavailable: "+err.Error()))
				return
			}
		}
	}
	voiceSettingsPut(s.dataDir, st)
	// A persisted change must take effect immediately: drop the health probe
	// cache so the next /api/v1/voice/status re-probes the new upstream.
	s.voiceStatus.mu.Lock()
	s.voiceStatus.fetchedAt = time.Time{}
	s.voiceStatus.result = voiceStatusResult{}
	s.voiceStatus.mu.Unlock()
	writeJSON(w, http.StatusOK, s.voiceConfigView())
}

func (s *Server) voiceKeychainSet(account, secret string) error {
	if s.keychain == nil {
		return errUnavailable("no keychain configured for voice secrets")
	}
	return s.keychain.Set(account, secret)
}

func (s *Server) voiceKeychainDelete(account string) error {
	if s.keychain == nil {
		return nil // nothing stored, nothing to delete
	}
	return s.keychain.Delete(account)
}

// validateVoiceBaseURL accepts only absolute http(s) URLs with a host — the
// voice upstream must be a real, dialable endpoint.
func validateVoiceBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("must be an absolute http(s) URL (got %q)", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https (got %q)", u.Scheme)
	}
	return nil
}
