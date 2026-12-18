// Live Voice Proxy: the Workbench's front door to the local voice service
// (STT + TTS), so the web UI and Tomtes never need to know where voice runs.
//
//   - GET  /api/v1/voice/status   — probe <voiceURL>/health (2.5s, 5s cache)
//   - GET  /api/v1/voice/voices   — proxy <voiceURL>/v1/audio/voices (3s)
//   - POST /api/v1/voice/stt      — forward multipart/raw audio to
//     <voiceURL>/v1/audio/transcriptions (30s)
//   - POST /api/v1/voice/tts      — forward JSON to <voiceURL>/v1/audio/speech
//     (45s), streaming the audio back
//   - POST /api/v1/voice/summarize — rewrite long/technical text into 1-3
//     plain-English spoken sentences via the configured summary LLM (with
//     deterministic markdown-strip fallback) so clients can pipeline TTS chunks
//
// The upstream URL comes from HIRDFORGE_WORKBENCH_VOICE_URL, then from the
// persisted Voice Settings (GET/PUT /api/v1/voice/config, voice_settings.go);
// the built-in default is EMPTY — an unconfigured server answers
// /api/v1/voice/status instantly with available:false, reason
// "not_configured" and never dials the network. Graceful degradation is the
// contract: an unreachable upstream is a 200 with available:false (status /
// voices) or a 503 JSON error (stt / tts) — never a bare 500, never a hang.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// envVoiceURL names the optional upstream override.
const envVoiceURL = "HIRDFORGE_WORKBENCH_VOICE_URL"

// envVoiceSummaryModel optionally overrides the model used by Plain-Language
// Spoken Summary Mode (POST /api/v1/voice/tts with summarize:true).
const (
	envVoiceSummaryModel    = "WORKBENCH_VOICE_SUMMARY_MODEL"
	envVoiceSummaryModelAlt = "HIRDFORGE_WORKBENCH_VOICE_SUMMARY_MODEL"
)

const (
	// voiceURLDefault is EMPTY by design: with no env URL and no persisted
	// Voice Settings the server is simply not configured — status answers
	// instantly with reason "not_configured" and nothing is ever dialed.
	voiceURLDefault     = ""
	voiceStatusTimeout  = 2500 * time.Millisecond
	voiceStatusCacheTTL = 5 * time.Second
	voiceListTimeout    = 3 * time.Second
	voiceSTTTimeout     = 30 * time.Second
	voiceTTSTimeout     = 45 * time.Second
	voiceSTTMaxBody     = 25 << 20 // 25 MiB
	// voiceTTSResponseMax caps the upstream TTS audio copied back to the client
	// so a hostile or buggy upstream cannot stream unbounded bytes through the
	// proxy (45s of mp3 at 320kbps is ~1.8 MiB; 25 MiB is generous).
	voiceTTSResponseMax = 25 << 20
	// voiceUpstreamErrEchoMax truncates echoed/logged upstream error bodies so a
	// large upstream error dump never lands in client responses or journal logs.
	voiceUpstreamErrEchoMax = 512
	// voiceSTTMaxTranscript caps the upstream STT response body read on a
	// successful (200) transcription: 4 MiB comfortably holds real Whisper
	// transcripts (far beyond the 512-byte error-echo cap) while still bounding
	// what a hostile upstream can stream through the proxy.
	voiceSTTMaxTranscript = 4 << 20
	voiceTTSTextMax       = 4000 // runes (verbatim TTS)
	// voiceTTSSummarizeTextMax caps raw input accepted when summarize:true so
	// long technical replies can be summarized in a single TTS request.
	voiceTTSSummarizeTextMax = 32000 // runes
	// voiceSummarizeInputMax caps the text forwarded to the local LLM prompt
	// so summarization stays comfortably within voiceSummarizeTimeout.
	voiceSummarizeInputMax    = 4000 // runes
	voiceSummarizeOutputMax   = 600  // runes (clean cap for spoken LLM summary)
	voiceSummarizePlainMax    = 180  // fast-path skip threshold
	voiceSummarizeFallbackMax = 360  // deterministic fallback sentence cap
	// voiceDefaultVoice: Kokoro-82M on CUDA — ~0.5s per sentence vs Orpheus-3B's
	// 9.5-20.5s (~20x faster). Orpheus voices stay selectable for expressiveness.
	voiceDefaultVoice  = "af_heart"
	voiceDefaultFormat = "wav"
	// voiceSTTMinAudioBytes: tiny fragments (accidental clicks, header-only
	// blobs) crash upstream PyAV with a 500 — short-circuit them as empty
	// transcripts instead.
	voiceSTTMinAudioBytes = 256
	// voiceTTSRetryDelay: brief pause before the single automatic TTS retry on
	// a 5xx upstream hiccup (transient Orpheus/SNAC resets).
	voiceTTSRetryDelay = 200 * time.Millisecond

	voiceSummarizeModeSkip     = ""
	voiceSummarizeModeLLM      = "1"
	voiceSummarizeModeFallback = "fallback"

	voiceSummarizePrompt = "You are relaying your own work to the user over a live voice call. Speak as yourself, in first person, talking directly to them. Rewrite the message below as 1 to 3 short, natural spoken sentences for someone listening on speakers during the call. Lead with the bottom-line outcome or answer, then key numbers or results, then any direct question waiting on the user. Strip file paths, IP addresses, commit hashes, URLs, code or JSON, markdown tables, and raw logs. Never open with robotic preamble like 'Here is a summary' or 'The assistant reports', and never narrate in the third person. Output only the spoken sentences."
)

// voiceSummarizeTimeout bounds the local LLM summary call so spoken playback
// never stalls. 8s (not 5s): long turns on the local lanes (e.g. swarm1 via
// LiteLLM on the LAN) can legitimately need more than 5 seconds; tests tighten
// it via package override.
var voiceSummarizeTimeout = 8000 * time.Millisecond

// voiceStatusCache is the in-memory health probe cache (a read cache, never
// load-bearing state): {result, fetchedAt}.
type voiceStatusCache struct {
	mu        sync.Mutex
	result    voiceStatusResult
	fetchedAt time.Time
}

type voiceStatusResult struct {
	Available bool   `json:"available"`
	URL       string `json:"url"`
	// Reason is the machine-readable outcome: "not_configured" (no env URL and
	// no persisted Voice Settings — answered instantly, nothing dialed), "ok"
	// (healthy probe), or "unreachable" (configured but the probe failed).
	Reason string `json:"reason,omitempty"`
	// LatencyMS is the health-probe round trip in milliseconds (healthy and
	// unreachable paths).
	LatencyMS int64 `json:"latency_ms"`
	// Provider is the effective voice provider label: "local", "openai",
	// "groq", or "elevenlabs".
	Provider        string `json:"provider,omitempty"`
	Error           string `json:"error,omitempty"`
	STTLoaded       any    `json:"stt_loaded,omitempty"`
	TTSLoaded       any    `json:"tts_loaded,omitempty"`
	TTSBackend      string `json:"tts_backend,omitempty"`
	TTSDefaultVoice string `json:"tts_default_voice,omitempty"`
	KokoroFallback  any    `json:"kokoro_fallback,omitempty"`
	// Non-secret cloud wiring metadata (Wave 1F): whether each voice leg is
	// configured, which TTS provider shape is active, and the configured model
	// names. API keys are NEVER included here (charter: never expose secrets).
	STTConfigured bool   `json:"stt_configured"`
	TTSConfigured bool   `json:"tts_configured"`
	TTSProvider   string `json:"tts_provider"`
	STTModel      string `json:"stt_model,omitempty"`
	TTSModel      string `json:"tts_model,omitempty"`
}

// decorateVoiceStatus merges the non-secret cloud config metadata into a voice
// status result on every return path (cached or fresh).
func (s *Server) decorateVoiceStatus(res voiceStatusResult) voiceStatusResult {
	res.STTConfigured = voiceSTTConfigured()
	res.TTSConfigured = voiceTTSConfigured()
	provider := strings.ToLower(strings.TrimSpace(s.voiceTTSProvider()))
	if provider == "" {
		provider = "openai"
	}
	res.TTSProvider = provider
	res.STTModel = strings.TrimSpace(s.voiceSTTModel())
	if m := strings.TrimSpace(s.voiceTTSModel()); m != "" {
		res.TTSModel = m
	} else {
		res.TTSModel = voiceTTSUpstreamDefaultModel
	}
	return res
}

// voiceHTTPClient is the shared client for upstream calls; per-call timeouts
// ride request contexts. Its dialer (voiceDialContext) pins private addresses
// to the operator-configured voice hosts only.
var voiceHTTPClient = voiceNewHTTPClient(voiceDialContext)

// voiceSummaryHTTPClient is the client used for the LLM summary call
// (summarizeForSpeechWithMode). Its dialer additionally allows the exact host
// of the resolved inference endpoint (resolveVoiceSummaryTarget) so an
// operator-configured local inference backend on a private LAN IP (e.g.
// LiteLLM at http://litellm.example:4000) is dialable instead of tripping the SSRF
// gate on every spoken summary. All other defenses are identical to
// voiceHTTPClient: cross-host redirects stay refused and unconfigured
// private/link-local/CGNAT/unspecified addresses stay refused.
var voiceSummaryHTTPClient = voiceNewHTTPClient(voiceSummaryDialContext)

func voiceNewHTTPClient(dial voiceDialerFunc) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DialContext:           dial,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		},
		// Refuse cross-host redirects: without this, a compromised or hostile voice
		// upstream could 302 the Bearer-authenticated voice call (and its
		// credentials) at any internal or external address — open-redirect SSRF.
		CheckRedirect: voiceCheckRedirect,
	}
}

// voiceDialerFunc matches net.Dialer's DialContext signature so test and prod
// dialers stay swappable.
type voiceDialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// voiceCheckRedirect refuses any redirect that leaves the configured voice
// host (the operator pinned it; a 302 must not pivot the authenticated voice
// call — and its Bearer credential — at internal or external addresses).
// Same-host redirects stay allowed.
func voiceCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("voice upstream redirect loop (>5 hops)")
	}
	if len(via) == 0 {
		return nil
	}
	initial, follow := via[0].URL, req.URL
	if !strings.EqualFold(initial.Hostname(), follow.Hostname()) {
		return fmt.Errorf("voice upstream refused cross-host redirect %s -> %s", initial.Host, follow.Host)
	}
	return nil
}

// voiceDialContext blocks dialing addresses other than the operator-configured
// voice host: the classic SSRF targets (169.254.169.254 cloud metadata and the
// other link-local/private ranges) stay refused unless the operator pinned them
// as the voice upstream. Self-hosted operators legitimately run Whisper/Kokoro
// on a LAN host, so the host of HIRDFORGE_WORKBENCH_VOICE_URL (operator-
// configured, never user-supplied) is allowed even when private; every other
// non-loopback private address is refused. Redirects remain refused by
// voiceCheckRedirect, so a 302 still cannot pivot the dial. Tests override to
// allow fixtures on non-loopback addresses.
var voiceDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	private := false
	ip := net.ParseIP(host)
	if ip == nil {
		if addrs, lerr := net.LookupIP(host); lerr == nil {
			for _, a := range addrs {
				if voiceAddrPrivate(a) {
					private = true
					break
				}
			}
		}
	} else if voiceAddrPrivate(ip) {
		private = true
	}
	if private && !voiceURLTargetsHost(host) {
		return nil, fmt.Errorf("voice upstream refused private address %s (not the configured voice host; set %s)", host, envVoiceURL)
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// voiceSummaryHosts is the exact set of hostname:port targets the summary
// dialer additionally allows past the SSRF gate: the resolved inference
// endpoint host from summarizeForSpeechWithMode (resolveVoiceSummaryTarget).
// It is written at the start of each summarize call (before any goroutine
// reads it) so a concurrent call to another endpoint can never widen it.
var voiceSummaryHosts = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

func voiceSummaryHostAllowed(hostPort string) bool {
	voiceSummaryHosts.Lock()
	defer voiceSummaryHosts.Unlock()
	return voiceSummaryHosts.m[hostPort]
}

func voiceSummaryHostSet(hostPort string) {
	voiceSummaryHosts.Lock()
	defer voiceSummaryHosts.Unlock()
	voiceSummaryHosts.m = map[string]bool{hostPort: true}
}

// voiceDialFunc is the underlying TCP dialer, overridable in tests.
var voiceDialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// voiceSummaryDialContext extends voiceDialContext with one extra allowance:
// the exact resolved LLM summary target host:port (voiceSummaryHosts) so an
// operator-configured local inference backend on a private LAN IP is dialable.
// Everything else matches the voice client: loopback and public hosts pass
// through voiceDialContext untouched, and link-local (169.254.0.0/16 metadata)
// or unspecified addresses are hard-refused even if registered as the summary
// target. Unconfigured RFC1918/CGNAT addresses stay refused.
var voiceSummaryDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if !voiceAddrPrivateString(host) || voiceURLTargetsHost(host) {
		return voiceDialContext(ctx, network, addr)
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return nil, fmt.Errorf("voice upstream refused %s (link-local/unspecified addresses are never dialable)", host)
	}
	if !voiceSummaryHostAllowed(addr) {
		return nil, fmt.Errorf("voice upstream refused private address %s (not the configured voice host; set %s or the LLM summary endpoint)", host, envVoiceURL)
	}
	conn, err := voiceDialFunc(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("summary upstream dial %s: %w", addr, err)
	}
	return conn, nil
}

// voiceAddrPrivateString reports whether host is a private-class address that
// the summary dialer must gate. Hostnames are resolved; unresolvable hosts are
// treated as non-private (the underlying dial will fail loudly).
func voiceAddrPrivateString(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return voiceAddrPrivate(ip)
	}
	if addrs, lerr := net.LookupIP(host); lerr == nil {
		for _, a := range addrs {
			if voiceAddrPrivate(a) {
				return true
			}
		}
	}
	return false
}

// voiceAddrPrivate reports whether addr is a non-loopback address that must
// never be dialed as a voice upstream unless the operator pinned it: RFC1918
// private ranges, link-local (169.254.0.0/16 — the cloud metadata target),
// link-local multicast, unspecified (0.0.0.0/::) and CGNAT (100.64.0.0/10).
// Go's IsPrivate() covers only RFC1918, so the link-local and CGNAT ranges are
// checked explicitly.
func voiceAddrPrivate(addr net.IP) bool {
	if addr.IsLoopback() {
		return false
	}
	return addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified() || voiceAddrCGNAT(addr)
}

// voiceAddrCGNAT reports whether addr is in the carrier-grade NAT range
// 100.64.0.0/10 (RFC 6598).
func voiceAddrCGNAT(addr net.IP) bool {
	v4 := addr.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

// voiceURLTargetsHost reports whether host names an operator-configured voice
// upstream (HIRDFORGE_WORKBENCH_VOICE_URL or a base URL persisted through
// Voice Settings), so its host is dialable even when it resolves to a private
// LAN address. Link-local metadata targets stay refused unless they ARE the
// configured voice host.
func voiceURLTargetsHost(host string) bool {
	for _, candidate := range voiceConfiguredURLs() {
		u, err := url.Parse(candidate)
		if err != nil {
			continue
		}
		if strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	return false
}

// voiceConfiguredURLs lists every operator-configured voice upstream URL: the
// env override plus every base URL persisted in a Voice Settings store (this
// process may host several data dirs in tests).
func voiceConfiguredURLs() []string {
	urls := make([]string, 0, 2)
	if u := strings.TrimSpace(os.Getenv(envVoiceURL)); u != "" {
		urls = append(urls, strings.TrimRight(u, "/"))
	}
	for _, st := range voiceSettingsAll() {
		if u := strings.TrimSpace(st.BaseURL); u != "" {
			urls = append(urls, strings.TrimRight(u, "/"))
		}
	}
	return urls
}

func voiceUpstreamURL() string {
	u := strings.TrimSpace(os.Getenv(envVoiceURL))
	if u == "" {
		u = voiceURLDefault
	}
	return strings.TrimRight(u, "/")
}

// voiceUpstreamConfigured reports whether ANY voice upstream is configured:
// the env override, a persisted Voice Settings base URL, or the (empty)
// built-in default.
func voiceUpstreamConfigured() bool {
	return strings.TrimSpace(voiceUpstreamURL()) != "" || len(voiceSettingsAll()) > 0
}

// voiceProviderLabel maps the effective base URL + TTS provider to the status
// label: "elevenlabs" when selected, "openai" for api.openai.com, "groq" for
// api.groq.com, else "local" (a reachable base URL implies a local backend).
func voiceProviderLabel(baseURL string, ttsProvider ...string) string {
	p := ""
	if len(ttsProvider) > 0 {
		p = ttsProvider[0]
	}
	if strings.EqualFold(strings.TrimSpace(p), voiceProviderElevenLabs) {
		return voiceProviderElevenLabs
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "local"
	}
	switch strings.ToLower(u.Hostname()) {
	case voiceOpenAIAudioHost:
		return "openai"
	case "api.groq.com":
		return "groq"
	}
	return "local"
}

// --- cloud STT/TTS resolution (Wave 1F) ------------------------------------------

// voiceResolveSTTModel picks the transcription model sent upstream:
//   - cloud (a voice API key is configured): STRICTLY the operator-configured
//     VOICE_STT_MODEL — the per-request model query/form field is ignored so a
//     client cannot pivot the request to expensive or unapproved cloud models
//     (Audit #6).
//   - keyless local Whisper: the per-request model override still wins
//     (unchanged backward-compatible behavior); unset leaves the field off
//     entirely so local Whisper keeps its own default.
func voiceResolveSTTModel(envModel, requestModel string, cloud bool) string {
	if m := strings.TrimSpace(envModel); m != "" {
		if cloud {
			return m
		}
		if r := strings.TrimSpace(requestModel); r != "" {
			return r
		}
		return m
	}
	if cloud {
		// Cloud with no operator model configured: never let a client pick the
		// model (upstream picks its own default).
		return ""
	}
	return strings.TrimSpace(requestModel)
}

// voiceTTSRequestModel picks the speech model sent upstream: the configured
// VOICE_TTS_MODEL wins; unconfigured keeps the historical hardcoded default.
func voiceTTSRequestModel(envModel string) string {
	if m := strings.TrimSpace(envModel); m != "" {
		return m
	}
	return voiceTTSUpstreamDefaultModel
}

// voiceTTSUpstreamDefaultModel preserves 100% backward compatibility: an
// unconfigured TTS model sends exactly what the local Kokoro/Speaches proxy
// has always received.
const voiceTTSUpstreamDefaultModel = "tts-1"

// envOpenAIAPIKey is the ambient OpenAI credential. It is ONLY ever honored as
// a fallback for voice STT/TTS when the voice URL targets api.openai.com — an
// ambient OpenAI key is never sent to a local (or any other) voice endpoint.
const envOpenAIAPIKey = "OPENAI_API_KEY"

const voiceOpenAIAudioHost = "api.openai.com"

// voiceProviderElevenLabs selects the ElevenLabs /v1/text-to-speech/{voice_id}
// shape; everything else (the default "openai") covers Kokoro, Speaches,
// OpenAI, and Groq-compatible /v1/audio/speech endpoints.
const voiceProviderElevenLabs = "elevenlabs"

// voiceConfiguredAPIKey resolves the outbound credential for a voice endpoint:
// the dedicated HIRDFORGE_WORKBENCH_VOICE_{STT,TTS}_API_KEY wins; otherwise an
// ambient OPENAI_API_KEY is used ONLY when baseURL targets api.openai.com. The
// returned key is never logged or echoed (charter: never expose secrets).
func voiceConfiguredAPIKey(explicit, baseURL string) string {
	if k := strings.TrimSpace(explicit); k != "" {
		return k
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !strings.EqualFold(u.Hostname(), voiceOpenAIAudioHost) {
		return ""
	}
	return strings.TrimSpace(os.Getenv(envOpenAIAPIKey))
}

// voiceSTTCloud reports whether the resolved voice STT endpoint is billed by
// the operator (a dedicated voice API key is configured, or the URL targets
// api.openai.com where an ambient OPENAI_API_KEY applies). Cloud endpoints pin
// strictly to the configured model so a client cannot pivot to expensive or
// unapproved models (Audit #6).
func (s *Server) voiceSTTCloud() bool {
	return voiceConfiguredAPIKey(s.voiceSTTAPIKeyResolved(), s.voiceEffectiveURL()) != ""
}

// voiceSTTConfigured reports whether a transcription backend is reachable:
// voice is always "configured" when a voice URL is present (the local default
// counts), so this is effectively always true in production — kept explicit
// (and overridable, like voiceSummarizeTimeout) so the 503 path stays testable.
var voiceSTTConfigured = func() bool {
	return voiceUpstreamConfigured()
}

// voiceTTSConfigured reports whether a speech backend is configured (see
// voiceSTTConfigured).
var voiceTTSConfigured = voiceSTTConfigured

// --- routes ---------------------------------------------------------------------

func (s *Server) registerVoiceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/voice/status", s.handleVoiceStatus)
	mux.HandleFunc("GET /api/v1/voice/voices", s.handleVoiceVoices)
	mux.HandleFunc("POST /api/v1/voice/stt", s.handleVoiceSTT)
	mux.HandleFunc("POST /api/v1/voice/tts", s.handleVoiceTTS)
	mux.HandleFunc("POST /api/v1/voice/summarize", s.handleVoiceSummarize)
	s.registerVoiceSettingsRoutes(mux)
}

// --- structured upstream-error logging -----------------------------------------

// logVoiceUpstreamError emits one journalctl-ready line for every upstream
// failure so live testing always shows exact facts.
func logVoiceUpstreamError(route string, status int, voice string, textLen int, audioBytes int, body []byte) {
	log.Printf("workbench-server: voice.%s upstream_status=%d voice=%q text_len=%d audio_bytes=%d body=%q",
		route, status, voice, textLen, audioBytes, string(voiceTruncateUpstreamBody(body)))
}

// voiceTruncateUpstreamBody caps an echoed/logged upstream error body at
// voiceUpstreamErrEchoMax bytes so a huge upstream error payload (some
// providers dump megabytes of metadata) never floods clients or journal logs.
func voiceTruncateUpstreamBody(body []byte) []byte {
	if len(body) <= voiceUpstreamErrEchoMax {
		return body
	}
	return append(body[:voiceUpstreamErrEchoMax:voiceUpstreamErrEchoMax], []byte("...")...)
}

// voiceSanitizeUpstreamError collapses a dial error into one short client-safe
// sentence (no internal paths, no raw stack).
func voiceSanitizeUpstreamError(err error) string {
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "voice upstream unreachable"
	}
	const max = 200
	if len(msg) > max {
		msg = msg[:max] + "..."
	}
	return msg
}

// --- status ---------------------------------------------------------------------

func (s *Server) handleVoiceStatus(w http.ResponseWriter, r *http.Request) {
	if cached, ok := s.voiceStatusFromCache(); ok {
		writeJSON(w, http.StatusOK, s.decorateVoiceStatus(cached))
		return
	}
	baseURL := s.voiceEffectiveURL()
	// Unconfigured: answer instantly (no network dial, no cache write) with
	// the machine-readable reason the UI renders as "Not configured".
	if baseURL == "" {
		writeJSON(w, http.StatusOK, s.decorateVoiceStatus(voiceStatusResult{
			Available: false,
			URL:       "",
			Reason:    "not_configured",
			Provider:  voiceSettingsProviderNone,
		}))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), voiceStatusTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		logVoiceUpstreamError("status", 0, "", 0, 0, []byte(err.Error()))
		writeJSON(w, http.StatusOK, s.decorateVoiceStatus(voiceStatusResult{
			Available: false, URL: baseURL, Reason: "unreachable",
			LatencyMS: 0, Provider: voiceProviderLabel(baseURL),
			Error: voiceSanitizeUpstreamError(err),
		}))
		return
	}
	start := time.Now()
	resp, err := voiceHTTPClient.Do(req)
	if err != nil {
		logVoiceUpstreamError("status", 0, "", 0, 0, []byte(err.Error()))
		writeJSON(w, http.StatusOK, s.decorateVoiceStatus(voiceStatusResult{
			Available: false, URL: baseURL, Reason: "unreachable",
			LatencyMS: time.Since(start).Milliseconds(), Provider: voiceProviderLabel(baseURL),
			Error: voiceSanitizeUpstreamError(err),
		}))
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		logVoiceUpstreamError("status", resp.StatusCode, "", 0, 0, raw)
		writeJSON(w, http.StatusOK, s.decorateVoiceStatus(voiceStatusResult{
			Available: false, URL: baseURL, Reason: "unreachable",
			LatencyMS: time.Since(start).Milliseconds(), Provider: voiceProviderLabel(baseURL),
			Error: fmt.Sprintf("upstream /health returned %d", resp.StatusCode),
		}))
		return
	}
	// Merge whatever the health body carries (flexible keys) over the base.
	var extra map[string]any
	_ = json.Unmarshal(raw, &extra)
	result := voiceStatusResult{
		Available: true, URL: baseURL, Reason: "ok",
		LatencyMS: time.Since(start).Milliseconds(),
		Provider:  voiceProviderLabel(baseURL, s.voiceTTSProvider()),
	}
	if v, ok := extra["stt_loaded"]; ok {
		result.STTLoaded = v
	}
	if v, ok := extra["tts_loaded"]; ok {
		result.TTSLoaded = v
	}
	if v, ok := extra["tts_backend"].(string); ok {
		result.TTSBackend = v
	}
	if v, ok := extra["tts_default_voice"].(string); ok {
		result.TTSDefaultVoice = v
	}
	if v, ok := extra["kokoro_fallback"]; ok {
		result.KokoroFallback = v
	}
	s.voiceStatus.mu.Lock()
	s.voiceStatus.result = result
	s.voiceStatus.fetchedAt = time.Now()
	s.voiceStatus.mu.Unlock()
	writeJSON(w, http.StatusOK, s.decorateVoiceStatus(result))
}

func (s *Server) voiceStatusFromCache() (voiceStatusResult, bool) {
	s.voiceStatus.mu.Lock()
	defer s.voiceStatus.mu.Unlock()
	if s.voiceStatus.fetchedAt.IsZero() || time.Since(s.voiceStatus.fetchedAt) > voiceStatusCacheTTL {
		return voiceStatusResult{}, false
	}
	return s.voiceStatus.result, true
}

// --- voices -----------------------------------------------------------------------

// voiceEntry is one normalized voice row.
type voiceEntry struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Engine string `json:"engine"`
}

type voiceVoicesResponse struct {
	Available    bool         `json:"available"`
	DefaultVoice string       `json:"default_voice,omitempty"`
	Voices       []voiceEntry `json:"voices"`
	// FastVoices are the Kokoro-82M CUDA voices (~0.5s synthesis); the UI
	// defaults to these. ExpressiveVoices keeps Orpheus-3B selectable.
	FastVoices       []voiceEntry `json:"fast_voices,omitempty"`
	ExpressiveVoices []voiceEntry `json:"expressive_voices,omitempty"`
}

func (s *Server) handleVoiceVoices(w http.ResponseWriter, r *http.Request) {
	baseURL := s.voiceEffectiveURL()
	if baseURL == "" || strings.EqualFold(strings.TrimSpace(s.voiceTTSProvider()), voiceSettingsProviderNone) {
		writeJSON(w, http.StatusOK, voiceVoicesResponse{Available: false, Voices: []voiceEntry{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), voiceListTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/audio/voices", nil)
	if err != nil {
		logVoiceUpstreamError("voices", 0, "", 0, 0, []byte(err.Error()))
		writeJSON(w, http.StatusOK, voiceVoicesResponse{Available: false, Voices: []voiceEntry{}})
		return
	}
	resp, err := voiceHTTPClient.Do(req)
	if err != nil {
		logVoiceUpstreamError("voices", 0, "", 0, 0, []byte(err.Error()))
		writeJSON(w, http.StatusOK, voiceVoicesResponse{Available: false, Voices: []voiceEntry{}})
		return
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		logVoiceUpstreamError("voices", resp.StatusCode, "", 0, 0, raw)
		writeJSON(w, http.StatusOK, voiceVoicesResponse{Available: false, Voices: []voiceEntry{}})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	voices := normalizeVoiceList(raw)
	respBody := voiceVoicesResponse{Available: true, DefaultVoice: voiceDefaultVoice, Voices: voices}
	fast, expressive := []voiceEntry{}, []voiceEntry{}
	for _, v := range voices {
		switch strings.ToLower(v.Engine) {
		case "kokoro":
			fast = append(fast, v)
		case "orpheus":
			expressive = append(expressive, v)
		}
	}
	if len(fast) == 0 && len(expressive) == 0 {
		// Untagged upstream: Kokoro ids look like `af_heart`/`am_fenrir`
		// (<lang>_<name>) — treat those as fast, everything else expressive.
		for _, v := range voices {
			if isKokoroVoiceID(v.ID) {
				fast = append(fast, v)
			} else {
				expressive = append(expressive, v)
			}
		}
	}
	respBody.FastVoices = fast
	respBody.ExpressiveVoices = expressive
	// Order the combined list Kokoro-first so the UI's top pick is the fast one.
	grouped := make(map[string]bool, len(voices))
	for _, v := range fast {
		grouped[v.ID] = true
	}
	for _, v := range expressive {
		grouped[v.ID] = true
	}
	ordered := make([]voiceEntry, 0, len(voices))
	ordered = append(ordered, fast...)
	ordered = append(ordered, expressive...)
	for _, v := range voices {
		if !grouped[v.ID] {
			ordered = append(ordered, v)
		}
	}
	respBody.Voices = ordered
	writeJSON(w, http.StatusOK, respBody)
}

// isKokoroVoiceID reports whether id matches Kokoro's `<lang>_<name>` naming
// (e.g. af_heart, am_fenrir, bf_alba) — used only when the upstream voices
// list carries no engine tags.
func isKokoroVoiceID(id string) bool {
	id = strings.TrimSpace(id)
	if len(id) < 4 || id[2] != '_' {
		return false
	}
	for i := 0; i < 2; i++ {
		c := id[i]
		if c < 'a' || c > 'z' {
			return false
		}
	}
	for i := 3; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// normalizeVoiceList handles the flexible upstream shapes:
//
//	{orpheus: [...] | {voices: [...]}, kokoro: [...] | {voices: [...]}, voices: [...]}
//
// Engine-tagged keys (orpheus/kokoro) are checked FIRST and sorted ahead of
// flat/unsorted entries; results are deduplicated by voice id, keeping the
// engine tag from orpheus/kokoro over untagged flat-voices duplicates.
// bare ["a","b"] arrays and {voices: [{id, label, engine}]} still work.
func normalizeVoiceList(raw []byte) []voiceEntry {
	out := []voiceEntry{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return out
	}
	var generic []any
	if err := json.Unmarshal([]byte(trimmed), &generic); err == nil {
		seen := map[string]bool{}
		for _, item := range generic {
			if e, ok := voiceEntryFromAny(item, ""); ok && !seen[e.ID] {
				seen[e.ID] = true
				out = append(out, e)
			}
		}
		return out
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return out
	}
	// Engine-tagged groups first: orpheus, then kokoro; flat voices last.
	for _, key := range []string{"orpheus", "kokoro", "voices"} {
		body, ok := obj[key]
		if !ok {
			continue
		}
		engine := ""
		switch key {
		case "orpheus":
			engine = "orpheus"
		case "kokoro":
			engine = "kokoro"
		}
		items := voiceItemsFromJSON(body)
		for _, item := range items {
			if e, ok := voiceEntryFromAny(item, engine); ok {
				out = append(out, e)
			}
		}
	}
	// Deduplicate by id, keeping the FIRST (engine-tagged) occurrence.
	seen := map[string]bool{}
	deduped := make([]voiceEntry, 0, len(out))
	for _, e := range out {
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		deduped = append(deduped, e)
	}
	return deduped
}

// voiceItemsFromJSON extracts list items from either a direct JSON array
// ["a", "b"] or a nested object {"voices": ["a", "b"]} shape.
func voiceItemsFromJSON(body json.RawMessage) []any {
	var items []any
	if err := json.Unmarshal(body, &items); err == nil {
		return items
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(body, &nested); err == nil {
		if inner, ok := nested["voices"]; ok {
			var innerItems []any
			if err := json.Unmarshal(inner, &innerItems); err == nil {
				return innerItems
			}
		}
	}
	return nil
}

func voiceEntryFromAny(item any, engine string) (voiceEntry, bool) {
	switch v := item.(type) {
	case string:
		id := strings.TrimSpace(v)
		if id == "" {
			return voiceEntry{}, false
		}
		return voiceEntry{ID: id, Label: id, Engine: engine}, true
	case map[string]any:
		id := ""
		for _, k := range []string{"id", "name", "voice"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				id = strings.TrimSpace(s)
				break
			}
		}
		if id == "" {
			return voiceEntry{}, false
		}
		label := id
		if s, ok := v["label"].(string); ok && strings.TrimSpace(s) != "" {
			label = strings.TrimSpace(s)
		}
		eng := engine
		if s, ok := v["engine"].(string); ok && strings.TrimSpace(s) != "" {
			eng = strings.TrimSpace(s)
		}
		return voiceEntry{ID: id, Label: label, Engine: eng}, true
	}
	return voiceEntry{}, false
}

// --- STT ------------------------------------------------------------------------

func (s *Server) handleVoiceSTT(w http.ResponseWriter, r *http.Request) {
	if !voiceSTTConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice STT not configured — set " + envVoiceURL + " (local Whisper or OpenAI/Groq cloud)",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), voiceSTTTimeout)
	defer cancel()
	body := http.MaxBytesReader(w, r.Body, voiceSTTMaxBody)
	// Cloud pinning: with a configured API key the operator's VOICE_STT_MODEL
	// is authoritative — the client's model override is ignored (Audit #6).
	cloud := s.voiceSTTCloud()

	// Build the upstream multipart request: file (+ optional model). audioBytes
	// counts the actual audio payload copied so tiny click fragments can be
	// short-circuited instead of crashing upstream PyAV with a 500.
	var upstreamBody bytes.Buffer
	var audioBytes int64
	// clientModel carries the per-request model override (query param on the
	// raw path, "model" form field on the multipart path) so the configured
	// VOICE_STT_MODEL can be resolved after forwarding.
	clientModel := strings.TrimSpace(r.URL.Query().Get("model"))
	mw := multipart.NewWriter(&upstreamBody)
	contentType := r.Header.Get("Content-Type")
	isMultipart := strings.HasPrefix(contentType, "multipart/")
	if isMultipart {
		if err := parseAndForwardMultipart(r, body, mw, &audioBytes, &clientModel, cloud); err != nil {
			// The MaxBytesReader cap fires first on an oversized upload; map it
			// to the same clean 413/too_large as the explicit oversize check so
			// a >25 MiB audio is rejected cleanly, never truncated (Audit #6).
			var maxBytes *http.MaxBytesError
			if errors.As(err, &maxBytes) {
				err = errTooLarge(fmt.Sprintf("audio exceeds %d bytes", voiceSTTMaxBody))
			}
			mapAPIError(w, err)
			return
		}
	} else {
		// Tiny-audio guard on the raw path: sniff the first voiceSTTMinAudioBytes
		// without buffering the whole payload, so header-only click fragments
		// return an empty transcript instead of crashing upstream PyAV with 500.
		head, err := io.ReadAll(io.LimitReader(body, voiceSTTMinAudioBytes))
		if err != nil {
			mapAPIError(w, errInvalid("read body: "+err.Error()))
			return
		}
		if len(head) == 0 {
			mapAPIError(w, errInvalid("audio body is required (multipart field \"file\" or raw audio)"))
			return
		}
		if len(head) < voiceSTTMinAudioBytes {
			writeJSON(w, http.StatusOK, map[string]any{"text": ""})
			return
		}
		raw, err := io.ReadAll(io.MultiReader(bytes.NewReader(head), body))
		if err != nil {
			mapAPIError(w, errInvalid("read body: "+err.Error()))
			return
		}
		audioBytes = int64(len(raw))
		ext := ".wav"
		if ct := strings.TrimSpace(strings.Split(contentType, ";")[0]); ct != "" && ct != "application/octet-stream" {
			switch ct {
			case "audio/wav", "audio/x-wav":
				ext = ".wav"
			case "audio/mpeg", "audio/mp3":
				ext = ".mp3"
			case "audio/ogg":
				ext = ".ogg"
			case "audio/flac":
				ext = ".flac"
			case "audio/webm", "video/webm":
				ext = ".webm"
			case "audio/mp4", "audio/x-mp4":
				ext = ".mp4"
			case "audio/m4a", "audio/x-m4a", "audio/mp4a":
				ext = ".m4a"
			case "audio/aac":
				ext = ".aac"
			}
		}
		partHeader := textproto.MIMEHeader{}
		partHeader.Set("Content-Disposition", `form-data; name="file"; filename="audio`+ext+`"`)
		if strings.TrimSpace(contentType) != "" {
			partHeader.Set("Content-Type", strings.Split(contentType, ";")[0])
		} else {
			partHeader.Set("Content-Type", "application/octet-stream")
		}
		part, err := mw.CreatePart(partHeader)
		if err != nil {
			mapAPIError(w, errInternal("build multipart: "+err.Error()))
			return
		}
		if _, err := part.Write(raw); err != nil {
			mapAPIError(w, errInternal("write multipart: "+err.Error()))
			return
		}
	}
	// Resolve the model once for both paths: with a cloud API key the
	// operator's VOICE_STT_MODEL is authoritative and the client's override is
	// ignored (Audit #6); on keyless local Whisper the per-request override
	// still wins; unset leaves the field off entirely.
	if m := strings.TrimSpace(voiceResolveSTTModel(s.voiceSTTModel(), clientModel, cloud)); m != "" {
		if err := mw.WriteField("model", m); err != nil {
			mapAPIError(w, errInternal("write model field: "+err.Error()))
			return
		}
	}
	// Tiny-audio guard: header-only / accidental-click fragments (< 256 bytes)
	// crash the voice server's PyAV pipeline with a 500 — return an empty transcript
	// instead of forwarding junk upstream.
	if audioBytes < voiceSTTMinAudioBytes {
		writeJSON(w, http.StatusOK, map[string]any{"text": ""})
		return
	}
	if err := mw.Close(); err != nil {
		mapAPIError(w, errInternal("close multipart: "+err.Error()))
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.voiceEffectiveURL()+"/v1/audio/transcriptions", &upstreamBody)
	if err != nil {
		logVoiceUpstreamError("stt", 0, "", 0, int(audioBytes), []byte(err.Error()))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if key := voiceConfiguredAPIKey(s.voiceSTTAPIKeyResolved(), s.voiceEffectiveURL()); key != "" {
		// Bearer credential for cloud STT (OpenAI/Groq-compatible); host-scoped
		// OPENAI_API_KEY fallback lives in voiceConfiguredAPIKey. Never logged.
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := voiceHTTPClient.Do(req)
	if err != nil {
		logVoiceUpstreamError("stt", 0, "", 0, int(audioBytes), []byte(err.Error()))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "voice service unreachable: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	// Branch on status FIRST: error bodies are read capped at
	// voiceUpstreamErrEchoMax (+1 byte so truncation is detectable), while a
	// successful transcript is read up to voiceSTTMaxTranscript so real
	// Whisper results larger than the error cap are never truncated.
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, voiceUpstreamErrEchoMax+1))
		logVoiceUpstreamError("stt", resp.StatusCode, "", 0, int(audioBytes), raw)
		writeJSON(w, resp.StatusCode, map[string]string{"error": fmt.Sprintf("voice stt failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(voiceTruncateUpstreamBody(raw))))})
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, voiceSTTMaxTranscript))
	// Return the upstream JSON ({"text": "..."}) as-is when it parses; else
	// wrap the raw body so the client always gets JSON.
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		writeJSON(w, http.StatusOK, obj)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"text": strings.TrimSpace(string(raw))})
}

// parseAndForwardMultipart copies the client's multipart form into the
// upstream multipart writer: the "file" part (and any other scalar fields).
// The "model" field also populates clientModel so the configured
// VOICE_STT_MODEL resolution stays a single source of truth.
func parseAndForwardMultipart(r *http.Request, body io.Reader, mw *multipart.Writer, audioBytes *int64, clientModel *string, cloud bool) error {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	boundary, ok := params["boundary"]
	if !ok || boundary == "" {
		return fmt.Errorf("multipart form without a boundary")
	}
	mr := multipart.NewReader(body, boundary)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := part.FormName()
		if name == "" {
			name = "file"
		}
		if name == "file" || name == "audio" {
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", `form-data; name="file"; filename=`+quoteMultipartFilename(part.FileName()))
			if ct := part.Header.Get("Content-Type"); ct != "" {
				h.Set("Content-Type", ct)
			}
			dst, err := mw.CreatePart(h)
			if err != nil {
				return err
			}
			// Read one byte past the cap so an oversized upload is rejected
			// cleanly (413) instead of silently truncated (Audit #6).
			n, err := io.Copy(dst, io.LimitReader(part, voiceSTTMaxBody+1))
			if err != nil {
				return err
			}
			if n > voiceSTTMaxBody {
				return errTooLarge(fmt.Sprintf("audio exceeds %d bytes", voiceSTTMaxBody))
			}
			if audioBytes != nil {
				*audioBytes += n
			}
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(part, 1<<16))
		if err != nil {
			return err
		}
		// The client's model field never rides through verbatim (Audit #6): it
		// only populates clientModel, and the caller writes the resolved model
		// (pinned to the operator's VOICE_STT_MODEL on cloud, per-request
		// override on keyless local) as a single field after both paths.
		if name == "model" {
			if clientModel != nil {
				if m := strings.TrimSpace(string(raw)); m != "" {
					*clientModel = m
				}
			}
			continue
		}
		if err := mw.WriteField(name, string(raw)); err != nil {
			return err
		}
	}
}

func quoteMultipartFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "audio.wav"
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
}

// newElevenLabsTTSRequest builds the ElevenLabs text-to-speech request:
// POST <voiceURL>/v1/text-to-speech/<voice_id> with the xi-api-key header
// (never logged), Accept: audio/mpeg, and {"text": ..., "model_id": ...}.
func newElevenLabsTTSRequest(ctx context.Context, baseURL, apiKey, model, voiceID, text string) (*http.Request, error) {
	payload, err := json.Marshal(map[string]any{
		"text":     text,
		"model_id": model,
	})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/v1/text-to-speech/%s", baseURL, url.PathEscape(voiceID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "audio/mpeg")
	if key := strings.TrimSpace(apiKey); key != "" {
		req.Header.Set("xi-api-key", key)
	}
	return req, nil
}

// --- Plain-Language Spoken Summary Mode ----------------------------------------

var (
	reVoiceThinkBlock     = regexp.MustCompile(`(?is)<think>.*?(?:</think>|$)`)
	reVoiceCodeFence      = regexp.MustCompile("(?s)```.*?(?:```|$)")
	reVoiceImage          = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	reVoiceLink           = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reVoiceURL            = regexp.MustCompile(`https?://\S+`)
	reVoiceFilePath       = regexp.MustCompile(`(?:^|[\s(\["'` + "`" + `])(?:/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)+|[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+){2,}|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\.[A-Za-z0-9]{1,5}\b)`)
	reVoiceMDHeader       = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
	reVoiceMDTable        = regexp.MustCompile(`(?m)^\s*\|.*\|`)
	reVoiceMDTableSep     = regexp.MustCompile(`(?m)^\s*\|?[\s|:-]*-[\s|:-]*\|[\s|:-]*$`)
	reVoiceMDBlockquote   = regexp.MustCompile(`(?m)^\s{0,3}>\s?`)
	reVoiceMDBullet       = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
	reVoiceMDNumbered     = regexp.MustCompile(`(?m)^\s*\d+[.)]\s+`)
	reVoiceMDHR           = regexp.MustCompile(`(?m)^\s*[-*_]{3,}\s*$`)
	reVoiceInlineCode     = regexp.MustCompile("`([^`\\n]*)`")
	reVoiceBoldDoubleStar = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	reVoiceBoldDoubleUnd  = regexp.MustCompile(`__([^_]+)__`)
	reVoiceStrike         = regexp.MustCompile(`~~([^~]+)~~`)
	reVoiceItalicStar     = regexp.MustCompile(`\*([^*\n]+)\*`)
)

// isShortPlainSpeech reports whether raw is already short and plain enough to
// send straight to TTS with zero LLM latency.
func isShortPlainSpeech(raw, cleaned string) bool {
	if cleaned == "" || len(cleaned) > voiceSummarizePlainMax {
		return false
	}
	if reVoiceThinkBlock.MatchString(raw) {
		return false
	}
	if strings.Contains(raw, "```") {
		return false
	}
	if reVoiceMDHeader.MatchString(raw) || reVoiceMDTable.MatchString(raw) {
		return false
	}
	if reVoiceURL.MatchString(raw) || reVoiceFilePath.MatchString(raw) {
		return false
	}
	return true
}

// stripMarkdownForSpeech deterministically cleans technical markdown (code
// fences, URLs, file paths, tables, headings, inline formatting) into plain
// speech capped at ~360 characters on a clean sentence boundary.
func stripMarkdownForSpeech(text string) string {
	return stripMarkdownForSpeechMax(text, voiceSummarizeFallbackMax)
}

func stripMarkdownForSpeechMax(text string, maxRunes int) string {
	s := text
	s = reVoiceThinkBlock.ReplaceAllString(s, " ")
	s = reVoiceCodeFence.ReplaceAllString(s, " ")
	s = reVoiceImage.ReplaceAllString(s, "$1")
	s = reVoiceLink.ReplaceAllString(s, "$1")
	s = reVoiceURL.ReplaceAllString(s, " ")
	s = reVoiceFilePath.ReplaceAllString(s, " ")
	s = reVoiceMDTableSep.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "|", " ")
	s = reVoiceMDHeader.ReplaceAllString(s, "")
	s = reVoiceMDBlockquote.ReplaceAllString(s, "")
	s = reVoiceMDBullet.ReplaceAllString(s, "")
	s = reVoiceMDNumbered.ReplaceAllString(s, "")
	s = reVoiceMDHR.ReplaceAllString(s, " ")
	s = reVoiceInlineCode.ReplaceAllString(s, "$1")
	s = strings.ReplaceAll(s, "`", "")
	s = reVoiceBoldDoubleStar.ReplaceAllString(s, "$1")
	s = reVoiceBoldDoubleUnd.ReplaceAllString(s, "$1")
	s = reVoiceStrike.ReplaceAllString(s, "$1")
	s = reVoiceItalicStar.ReplaceAllString(s, "$1")
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 {
		s = truncateSpeechSentence(s, maxRunes)
	}
	return s
}

func truncateSpeechSentence(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	window := string(runes[:maxRunes])
	boundary := -1
	for _, sep := range []string{". ", "! ", "? "} {
		if idx := strings.LastIndex(window, sep); idx > boundary {
			boundary = idx
		}
	}
	if boundary >= 40 {
		return strings.TrimSpace(window[:boundary+1])
	}
	// Check if the window itself ends right on sentence punctuation.
	trimmed := strings.TrimSpace(window)
	if strings.HasSuffix(trimmed, ".") || strings.HasSuffix(trimmed, "!") || strings.HasSuffix(trimmed, "?") {
		return trimmed
	}
	if space := strings.LastIndex(window, " "); space >= 40 {
		return strings.TrimSpace(window[:space])
	}
	return trimmed
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

func voiceFallbackSpeech(raw string) string {
	if s := stripMarkdownForSpeech(raw); s != "" {
		return s
	}
	return "See the reply on screen."
}

// resolveVoiceSummaryTarget locates the configured OpenAI-compatible inference
// endpoint and model for Plain-Language Spoken Summary Mode. Returns ok=false
// when no endpoint or model is configured (triggering instant deterministic
// fallback).
func (s *Server) resolveVoiceSummaryTarget() (baseURL, apiKey, model string, ok bool) {
	if s.store != nil {
		var chosen *storepkg.InferenceEndpoint
		eps := s.store.ListEndpoints()
		for i := range eps {
			e := eps[i]
			if e.ArchivedAt != nil {
				continue
			}
			if e.Name == defaultEndpointName {
				chosen = &e
				break
			}
			if chosen == nil {
				chosen = &e
			}
		}
		if chosen != nil {
			baseURL = agentInferenceBase(chosen.BaseURL)
			apiKey = s.endpointKeyBestEffort(*chosen)
		}
	}
	if baseURL == "" && strings.TrimSpace(s.cfg.InferenceURL) != "" {
		baseURL = agentInferenceBase(s.cfg.InferenceURL)
		apiKey = s.cfg.InferenceAPIKey
	}
	if baseURL == "" {
		return "", "", "", false
	}

	// Model precedence: explicit env override -> server default -> configured
	// models list -> probed models on the resolved endpoint.
	for _, candidate := range []string{
		os.Getenv(envVoiceSummaryModel),
		os.Getenv(envVoiceSummaryModelAlt),
		s.cfg.DefaultModel,
	} {
		if m := strings.TrimSpace(candidate); m != "" {
			model = m
			break
		}
	}
	if model == "" {
		model = pickVoiceSummaryModel(s.cfg.Models)
	}
	if model == "" {
		model = pickVoiceSummaryModel(s.pickerModels(baseURL))
	}
	if model == "" {
		return "", "", "", false
	}
	return baseURL, apiKey, model, true
}

// voiceSummaryPreferredModels orders fast multi-slot local chat lanes ahead of
// single-slot/auxiliary/cloud lanes when no explicit summary model is configured.
var voiceSummaryPreferredModels = []string{
	"swarm1",
	"swarm2",
	"cyber1",
	"cyber2",
	"fast",
	"worker",
	"swarm",
}

// voiceSummaryDeprioritizedModels are valid chat models that should only be
// selected for voice summarization when no faster local chat lane is available.
var voiceSummaryDeprioritizedModels = map[string]bool{
	"clem":     true,
	"cloud":    true,
	"frontier": true,
}

func isVoiceAudioOnlyModel(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "stt", "tts":
		return true
	default:
		return false
	}
}

// pickVoiceSummaryModel selects the best default chat model from candidates for
// low-latency spoken summaries:
//  1. Fast multi-slot local lanes (swarm1, swarm2, cyber1, cyber2, fast, worker, swarm).
//  2. First non-audio, non-deprioritized model.
//  3. First non-audio model (e.g. clem, cloud, frontier).
//
// Audio-only endpoints ("stt", "tts") are never chosen.
func pickVoiceSummaryModel(candidates []string) string {
	var nonAudio []string
	for _, raw := range candidates {
		m := strings.TrimSpace(raw)
		if m == "" || isVoiceAudioOnlyModel(m) {
			continue
		}
		nonAudio = append(nonAudio, m)
	}
	if len(nonAudio) == 0 {
		return ""
	}
	for _, pref := range voiceSummaryPreferredModels {
		for _, m := range nonAudio {
			if strings.EqualFold(m, pref) {
				return m
			}
		}
	}
	for _, m := range nonAudio {
		if !voiceSummaryDeprioritizedModels[strings.ToLower(m)] {
			return m
		}
	}
	return nonAudio[0]
}

// summarizeForSpeech rewrites long/technical assistant text into 1–3 natural
// plain-English sentences using the configured local inference endpoint with a
// strict timeout and deterministic zero-risk fallback.
func (s *Server) summarizeForSpeech(ctx context.Context, text string) (spoken string, summarized bool) {
	out, mode := s.summarizeForSpeechWithMode(ctx, text)
	return out, mode == voiceSummarizeModeLLM
}

type voiceSummaryDetail struct {
	Text  string
	Mode  string
	Model string
	MS    int64
}

func (s *Server) summarizeForSpeechWithMode(ctx context.Context, text string) (spoken string, mode string) {
	res := s.summarizeForSpeechDetail(ctx, text)
	return res.Text, res.Mode
}

func voiceSummaryErrClass(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "transport_error"
}

func (s *Server) summarizeForSpeechDetail(ctx context.Context, text string) voiceSummaryDetail {
	cleaned := stripMarkdownForSpeechMax(text, 0)
	if isShortPlainSpeech(text, cleaned) {
		return voiceSummaryDetail{Text: cleaned, Mode: voiceSummarizeModeSkip}
	}

	baseURL, apiKey, model, ok := s.resolveVoiceSummaryTarget()
	if !ok {
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}

	sumCtx, cancel := context.WithTimeout(ctx, voiceSummarizeTimeout)
	defer cancel()

	llmInput := truncateRunes(text, voiceSummarizeInputMax)
	reqBody, err := json.Marshal(map[string]any{
		"model":            model,
		"temperature":      0.2,
		"max_tokens":       180,
		"stream":           false,
		"reasoning_effort": "none",
		"chat_template_kwargs": map[string]any{
			"enable_thinking": false,
		},
		"messages": []map[string]string{
			{"role": "system", "content": voiceSummarizePrompt},
			{"role": "user", "content": llmInput},
		},
	})
	if err != nil {
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}

	endpoint := strings.TrimRight(baseURL, "/") + "/v1/chat/completions"
	req, err := http.NewRequestWithContext(sumCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// Pin the dial allowance to exactly the resolved summary target
	// (host:port) so the SSRF gate can verify it: an operator-configured local
	// inference backend on a private LAN IP is dialable, everything else stays
	// refused. Set before the request; concurrent calls overwrite with their
	// own single target (each call registers immediately before Do).
	if u, uerr := url.Parse(endpoint); uerr == nil {
		voiceSummaryHostSet(u.Host)
	}

	start := time.Now()
	resp, err := voiceSummaryHTTPClient.Do(req)
	if err != nil {
		log.Printf("workbench-server: voice.summarize fallback model=%q ms=%d reason=%s",
			model, time.Since(start).Milliseconds(), voiceSummaryErrClass(err))
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		log.Printf("workbench-server: voice.summarize fallback model=%q status=%d body_bytes=%d ms=%d",
			model, resp.StatusCode, bodyBytes, time.Since(start).Milliseconds())
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || len(out.Choices) == 0 {
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}

	summary := reVoiceThinkBlock.ReplaceAllString(out.Choices[0].Message.Content, " ")
	summary = strings.ReplaceAll(summary, "`", "")
	summary = strings.Join(strings.Fields(summary), " ")
	summary = strings.Trim(summary, `"`)
	summary = strings.TrimSpace(summary)
	if summary == "" {
		log.Printf("workbench-server: voice.summarize fallback model=%q err=empty_summary", model)
		return voiceSummaryDetail{Text: voiceFallbackSpeech(text), Mode: voiceSummarizeModeFallback}
	}
	summary = truncateSpeechSentence(summary, voiceSummarizeOutputMax)
	elapsedMS := time.Since(start).Milliseconds()
	log.Printf("workbench-server: voice.summarize ok model=%q ms=%d in_len=%d out_len=%d",
		model, elapsedMS, len(text), len(summary))
	return voiceSummaryDetail{
		Text:  summary,
		Mode:  voiceSummarizeModeLLM,
		Model: model,
		MS:    elapsedMS,
	}
}

type voiceSummarizeRequest struct {
	Text string `json:"text"`
}

type voiceSummarizeResponse struct {
	Text       string `json:"text"`
	Summarized bool   `json:"summarized"`
	Model      string `json:"model,omitempty"`
	MS         int64  `json:"ms,omitempty"`
}

func (s *Server) handleVoiceSummarize(w http.ResponseWriter, r *http.Request) {
	var req voiceSummarizeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		mapAPIError(w, errInvalid("text is required"))
		return
	}
	if utf8.RuneCountInString(text) > voiceTTSSummarizeTextMax {
		mapAPIError(w, errInvalid(fmt.Sprintf("text must be at most %d characters", voiceTTSSummarizeTextMax)))
		return
	}
	res := s.summarizeForSpeechDetail(r.Context(), text)
	out := voiceSummarizeResponse{
		Text:       truncateRunes(res.Text, voiceTTSTextMax),
		Summarized: res.Mode == voiceSummarizeModeLLM,
	}
	if res.Mode == voiceSummarizeModeLLM {
		out.Model = res.Model
		out.MS = res.MS
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// --- TTS ------------------------------------------------------------------------

type voiceTTSRequest struct {
	Text           string   `json:"text"`
	Voice          string   `json:"voice"`
	Speed          *float64 `json:"speed"`
	ResponseFormat string   `json:"response_format"`
	Summarize      bool     `json:"summarize,omitempty"`
}

func (s *Server) handleVoiceTTS(w http.ResponseWriter, r *http.Request) {
	if !voiceTTSConfigured() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "voice TTS not configured — set " + envVoiceURL + " (local Kokoro/Speaches, OpenAI/Groq cloud, or ElevenLabs)",
		})
		return
	}
	var req voiceTTSRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		mapAPIError(w, errInvalid("text is required"))
		return
	}
	maxText := voiceTTSTextMax
	if req.Summarize {
		maxText = voiceTTSSummarizeTextMax
	}
	if utf8.RuneCountInString(text) > maxText {
		mapAPIError(w, errInvalid(fmt.Sprintf("text must be at most %d characters", maxText)))
		return
	}
	summarizeHeader := ""
	if req.Summarize {
		spoken, mode := s.summarizeForSpeechWithMode(r.Context(), text)
		text = truncateRunes(spoken, voiceTTSTextMax)
		summarizeHeader = mode
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = voiceDefaultVoice
	}
	format := strings.TrimSpace(req.ResponseFormat)
	if format == "" {
		format = voiceDefaultFormat
	}
	speed := 1.0
	if req.Speed != nil {
		speed = *req.Speed
	}
	provider := strings.ToLower(strings.TrimSpace(s.voiceTTSProvider()))
	if provider == "" {
		provider = "openai"
	}
	ttsModel := voiceTTSRequestModel(s.voiceTTSModel())
	ctx, cancel := context.WithTimeout(r.Context(), voiceTTSTimeout)
	defer cancel()
	newUpReq := func() (*http.Request, error) {
		if provider == voiceProviderElevenLabs {
			// ElevenLabs: POST <base>/v1/text-to-speech/<voice_id> with the
			// xi-api-key header and {"text": ..., "model_id": ...} JSON. The
			// voice ID is the ElevenLabs voice; fall back to the account's
			// default voice selector when the request names none.
			elVoice := voice
			if elVoice == voiceDefaultVoice {
				elVoice = "21m00Tcm4TlvDq8ikWAM" // ElevenLabs "Rachel" default voice
			}
			return newElevenLabsTTSRequest(ctx, s.voiceEffectiveURL(), voiceConfiguredAPIKey(s.voiceTTSAPIKeyResolved(), s.voiceEffectiveURL()), ttsModel, elVoice, text)
		}
		payload, err := json.Marshal(map[string]any{
			"model":           ttsModel,
			"input":           text,
			"voice":           voice,
			"response_format": format,
			"speed":           speed,
		})
		if err != nil {
			return nil, err
		}
		upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.voiceEffectiveURL()+"/v1/audio/speech", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		upReq.Header.Set("Content-Type", "application/json")
		if key := voiceConfiguredAPIKey(s.voiceTTSAPIKeyResolved(), s.voiceEffectiveURL()); key != "" {
			// Bearer credential for cloud TTS (OpenAI/Groq-compatible);
			// host-scoped OPENAI_API_KEY fallback lives in
			// voiceConfiguredAPIKey. Never logged.
			upReq.Header.Set("Authorization", "Bearer "+key)
		}
		return upReq, nil
	}
	upReq, err := newUpReq()
	if err != nil {
		logVoiceUpstreamError("tts", 0, voice, len([]rune(text)), 0, []byte(err.Error()))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	resp, err := voiceHTTPClient.Do(upReq)
	if err != nil {
		logVoiceUpstreamError("tts", 0, voice, len([]rune(text)), 0, []byte(err.Error()))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "voice service unreachable: " + err.Error()})
		return
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, voiceUpstreamErrEchoMax+1))
		resp.Body.Close()
		// Single automatic retry on a 5xx: transient Orpheus-3B / SNAC hiccups
		// usually clear in a fraction of a second. Network errors and 4xx are
		// never retried.
		if resp.StatusCode >= 500 {
			logVoiceUpstreamError("tts", resp.StatusCode, voice, len([]rune(text)), 0, raw)
			log.Printf("workbench-server: voice.tts retrying after upstream %d in %s", resp.StatusCode, voiceTTSRetryDelay)
			select {
			case <-ctx.Done():
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "voice service unreachable: " + ctx.Err().Error()})
				return
			case <-time.After(voiceTTSRetryDelay):
			}
			upReq, err := newUpReq()
			if err != nil {
				logVoiceUpstreamError("tts", 0, voice, len([]rune(text)), 0, []byte(err.Error()))
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
				return
			}
			resp, err = voiceHTTPClient.Do(upReq)
			if err != nil {
				logVoiceUpstreamError("tts", 0, voice, len([]rune(text)), 0, []byte(err.Error()))
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "voice service unreachable: " + err.Error()})
				return
			}
			if resp.StatusCode != http.StatusOK {
				raw, _ = io.ReadAll(io.LimitReader(resp.Body, voiceUpstreamErrEchoMax+1))
				resp.Body.Close()
				logVoiceUpstreamError("tts", resp.StatusCode, voice, len([]rune(text)), 0, raw)
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("voice tts failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(voiceTruncateUpstreamBody(raw))))})
				return
			}
		} else {
			logVoiceUpstreamError("tts", resp.StatusCode, voice, len([]rune(text)), 0, raw)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("voice tts failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(voiceTruncateUpstreamBody(raw))))})
			return
		}
	} else {
		defer resp.Body.Close()
	}
	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		ct = "audio/" + voiceDefaultFormat
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	if summarizeHeader != "" {
		w.Header().Set("X-Voice-Summarized", summarizeHeader)
	}
	w.WriteHeader(http.StatusOK)
	// Cap the proxied audio so a hostile/buggy upstream cannot stream unbounded
	// bytes through the proxy (Audit #6).
	_, _ = io.Copy(w, io.LimitReader(resp.Body, voiceTTSResponseMax))
}
