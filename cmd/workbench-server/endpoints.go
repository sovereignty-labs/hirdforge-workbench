package main

// Task 9.4 — connected endpoints + effort passthrough.
//
// An inference endpoint is a connected OpenAI-compatible base (name,
// base_url) whose API key lives in the OS keychain: auth_ref is the
// keychain account (or the "none" sentinel when the endpoint needs no
// key), never the key itself. The key's only destinations are RAM (for
// the life of a turn) and the OS keychain — never SQLite, never an event
// payload, never a log line, never a file.
//
// The env inference URL/key (HIRDFORGE_WORKBENCH_INFERENCE_URL / _API_KEY)
// is the migrated default: at startup, when no endpoint row exists, it is
// installed as the row named "default" and the env key is written to the
// keychain (env-wins, the Phase 6 bearer posture — no plaintext key file).
// At turn time the env key still wins for the endpoint whose base URL is
// the env URL, so an operator who changes the env key does not have to
// re-save the endpoint.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	// endpointNone is the auth_ref sentinel: the endpoint needs no key.
	endpointNone = "none"
	// defaultEndpointName is the migrated env endpoint's name.
	defaultEndpointName = "default"
)

// inferenceKeyAccount is the keychain account for an endpoint's API key:
// namespaced so it cannot collide with the bearer-token or Gitea-token
// accounts, keyed by base URL (two endpoints on the same server share the
// key — the last write wins, documented in the API contract).
func inferenceKeyAccount(baseURL string) string {
	return "inference/" + strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

// resolvedEndpoint is what a turn runs against: the base URL, the key
// (RAM-only, for the life of the turn), and the endpoint row id ("" for
// the env-implicit endpoint — tests and pre-migration servers).
type resolvedEndpoint struct {
	ID      string
	Name    string
	BaseURL string
	Key     string
}

// turnEnv is what a session runs with (Task 9.4): the resolved endpoint
// and the effort snapshot ("" = omit reasoning_effort on the wire).
type turnEnv struct {
	endpoint resolvedEndpoint
	effort   string
	// origin is the automation provenance of the session (zero for
	// operator-initiated turns): stamped onto the session's lifecycle events
	// so the automations recursion guard sees them.
	origin automationOrigin
	// prompt, when non-empty, is what runSession sends the model as
	// harness.TurnSpec.Prompt (e.g. an expanded pack /command body), while
	// Session.Task keeps the concise operator input for persistence, the
	// session resource, and logs. Empty means send Session.Task.
	prompt string
	// maxToolRounds (H1-B) is the squad-role per-turn tool-round cap: when
	// > 0 the native loop uses it instead of the server default
	// (s.cfg.MaxToolRounds). 0 means "keep the server default".
	maxToolRounds int
	// voiceCall (Wave 2B) marks a turn whose user spoke through an active
	// voice call: the brevity hint is prepended to the model prompt and the
	// session id is flagged so a voice steer's hint reaches the drain.
	voiceCall bool
	// Wave 3.7 (trust leases): authenticated operator and resolved harness
	// identity bound to this session for strict lease isolation.
	operatorID string
	harnessID  string
}

// probeResult is one endpoint's last-known model probe (the picker's
// state): the model list, or the failure (loud in the picker, never a
// silent empty).
type probeResult struct {
	Models   []string
	Err      string
	At       string
	probedAt time.Time
	seq      uint64
}

// probedTime returns the highest-resolution probe timestamp available for
// deterministic ordering between healthy endpoints.
func (r probeResult) probedTime() time.Time {
	if !r.probedAt.IsZero() {
		return r.probedAt
	}
	if r.At == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, r.At); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, r.At); err == nil {
		return t
	}
	return time.Time{}
}

// migrateDefaultEndpoint installs the env inference URL as the first
// endpoint (the Task 9.4 migration): when HIRDFORGE_WORKBENCH_INFERENCE_URL
// is set and no endpoint row exists, a row named "default" is created with
// that URL. The env API key (when set) is written to the keychain under
// the URL's account so it survives a restart without the env (env-wins,
// the Phase 6 bearer posture). A keychain fault is loud on stderr and the
// row is still created — the env key works for this launch. When endpoint
// rows already exist, nothing is installed: the operator's endpoints are
// the source of truth and the env URL is not re-installed.
func (s *Server) migrateDefaultEndpoint() {
	if s.cfg.InferenceURL == "" {
		return
	}
	if len(s.store.ListEndpoints()) > 0 {
		return
	}
	account := inferenceKeyAccount(s.cfg.InferenceURL)
	authRef := endpointNone
	if s.cfg.InferenceAPIKey != "" {
		authRef = account
		if err := s.keychain.Set(account, s.cfg.InferenceAPIKey); err != nil {
			fmt.Fprintf(os.Stderr, "workbench-server: keychain unavailable (%v); the default endpoint's key is env-only for this launch\n", err)
		}
	}
	ep, err := s.store.CreateEndpoint(storepkg.InferenceEndpoint{
		Name:    defaultEndpointName,
		BaseURL: s.cfg.InferenceURL,
		AuthRef: authRef,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "workbench-server: could not install the default endpoint: %v\n", err)
		return
	}
	s.event("endpoint.migrated", eventRefs{}, map[string]any{
		"endpoint": ep.ID, "name": ep.Name, "base_url": ep.BaseURL, "auth_ref": ep.AuthRef,
	})
}

// agentInferenceBase normalizes a base URL for the loop: the in-tree
// agent appends /v1/chat/completions to InferenceURL, so an operator's
// `http://host:4000/v1` form (the spec's example — and what the probe
// rule accepts) must not double the suffix. The stored base_url stays
// as the operator wrote it; this is a use-time normalization.
func agentInferenceBase(baseURL string) string {
	return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/v1")
}

// resolveEndpointForThread resolves the thread's endpoint selector to a
// live endpoint + key (Task 9.4). Precedence: the thread's endpoint_id,
// then a healthy usable endpoint (preferring "default" case-insensitively,
// then the most recently probed healthy endpoint), then the legacy
// unprobed/errored "default" row, then the env implicit endpoint, then
// the first live fallback row. A missing key is a loud error naming the
// endpoint — never a silent keyless call.
func (s *Server) resolveEndpointForThread(th storepkg.Thread) (resolvedEndpoint, error) {
	var ep *storepkg.InferenceEndpoint
	if th.EndpointID != nil {
		e, ok := s.store.GetEndpoint(*th.EndpointID)
		if !ok {
			return resolvedEndpoint{}, errInvalid("unknown endpoint " + *th.EndpointID + ": " + s.knownEndpoints())
		}
		if e.ArchivedAt != nil {
			return resolvedEndpoint{}, errConflict("endpoint " + e.ID + " is archived: pick another in the thread selectors")
		}
		ep = &e
	} else {
		if healthy := s.preferredHealthyEndpoint(); healthy != nil {
			ep = healthy
		} else {
			for _, e := range s.store.ListEndpoints() {
				if strings.EqualFold(strings.TrimSpace(e.Name), defaultEndpointName) && e.ArchivedAt == nil {
					e := e
					ep = &e
					break
				}
			}
			if ep == nil && s.cfg.InferenceURL != "" {
				// The env implicit endpoint (pre-9.4): the legacy posture
				// holds — a missing env key is the legacy loud error.
				if s.cfg.InferenceAPIKey == "" {
					return resolvedEndpoint{}, errInvalid(fmt.Sprintf("no inference API key configured: set %s", envInferAPIKey))
				}
				return resolvedEndpoint{BaseURL: agentInferenceBase(s.cfg.InferenceURL), Name: defaultEndpointName, Key: s.cfg.InferenceAPIKey}, nil
			}
			if ep == nil {
				// Fresh installs (the FirstRunWizard) store endpoints in SQLite
				// only: fall back to the first live row so unprobed manual
				// endpoints or error diagnostics still resolve clearly.
				if first := s.defaultEndpointForFallback(); first != nil {
					ep = first
				} else {
					return resolvedEndpoint{}, errInvalid("no inference endpoint configured: add one in settings (or set " + envInferURL + ")")
				}
			}
		}
	}
	key, err := s.endpointKey(*ep)
	if err != nil {
		return resolvedEndpoint{}, err
	}
	return resolvedEndpoint{ID: ep.ID, Name: ep.Name, BaseURL: agentInferenceBase(ep.BaseURL), Key: key}, nil
}

// endpointUsable reports whether ep is non-archived and its last-known probe
// succeeded with at least one non-empty usable model. Mirrors the frontend
// hasUsableInferenceEndpoint contract.
func (s *Server) endpointUsable(ep storepkg.InferenceEndpoint) (probeResult, bool) {
	if ep.ArchivedAt != nil {
		return probeResult{}, false
	}
	r, ok := s.lastProbe(ep.BaseURL)
	if !ok || r.Err != "" {
		return probeResult{}, false
	}
	for _, m := range s.pickerModels(ep.BaseURL) {
		if strings.TrimSpace(m) != "" {
			return r, true
		}
	}
	return probeResult{}, false
}

// hasUsableEndpoint reports whether at least one non-archived inference
// endpoint has probed cleanly and exposes at least one usable model.
func (s *Server) hasUsableEndpoint() bool {
	return s.preferredHealthyEndpoint() != nil
}

// endpointHasChatModel reports whether ep exposes at least one usable model
// that looks chat-capable (not filtered out by isNonChatModelID).
func (s *Server) endpointHasChatModel(ep storepkg.InferenceEndpoint) bool {
	for _, m := range s.pickerModels(ep.BaseURL) {
		if strings.TrimSpace(m) != "" && !isNonChatModelID(m) {
			return true
		}
	}
	return false
}

// preferredHealthyEndpoint returns the preferred healthy, usable endpoint
// (!Archived && ProbeError == "" && at least one usable model):
//  1. First pass: healthy usable endpoints with at least one chat-capable model
//     (preferring "default" case-insensitively, else the most recently probed
//     endpoint, with first-seen winning on tie).
//  2. Second pass (only if no chat-capable healthy endpoint exists): healthy
//     usable endpoints with any non-empty model using the same preference order.
func (s *Server) preferredHealthyEndpoint() *storepkg.InferenceEndpoint {
	endpoints := s.store.ListEndpoints()
	pick := func(requireChat bool) *storepkg.InferenceEndpoint {
		var best *storepkg.InferenceEndpoint
		var bestTime time.Time
		var bestSeq uint64
		for _, e := range endpoints {
			res, ok := s.endpointUsable(e)
			if !ok {
				continue
			}
			if requireChat && !s.endpointHasChatModel(e) {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(e.Name), defaultEndpointName) {
				e := e
				return &e
			}
			pt := res.probedTime()
			if best == nil || pt.After(bestTime) || (pt.Equal(bestTime) && res.seq > bestSeq) {
				e := e
				best = &e
				bestTime = pt
				bestSeq = res.seq
			}
		}
		return best
	}
	if chat := pick(true); chat != nil {
		return chat
	}
	return pick(false)
}

// nonChatModelSubstrings matches model IDs that represent non-chat models
// (embeddings, rerankers, transcription, TTS, image generation, moderation,
// audio/realtime-only models) so fallback chat selection never picks one
// when chat-capable models are available.
var nonChatModelSubstrings = []string{
	"embed",
	"rerank",
	"whisper",
	"tts",
	"kokoro",
	"dall-e",
	"imagen",
	"gpt-image",
	"moderation",
	"audio-",
	"-audio",
	"transcribe",
	"speech",
	"realtime-",
	"-realtime",
	"minilm",
	"bge-",
	"e5-",
	"mxbai-",
	"text-similarity",
	"code-search",
}

// isNonChatModelID reports whether a model ID looks like a non-chat model
// (embedding, reranker, transcription, TTS, image-only, moderation, etc.).
func isNonChatModelID(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	if lower == "" {
		return true
	}
	for _, tok := range nonChatModelSubstrings {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// pickBestChatModel returns the first chat-capable model in models, skipping
// non-chat model IDs (embeddings, rerankers, transcription, TTS, image-only,
// moderation, etc.). If every entry looks non-chat, it gracefully falls back
// to the first non-empty model so custom/unexpected model names never break.
func pickBestChatModel(models []string) string {
	firstNonEmpty := ""
	for _, m := range models {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		if firstNonEmpty == "" {
			firstNonEmpty = trimmed
		}
		if !isNonChatModelID(trimmed) {
			return trimmed
		}
	}
	return firstNonEmpty
}

// endpointKey resolves an endpoint's API key: env-wins when the endpoint's
// base URL is the env URL and the env key is set (the migrated default's
// posture); otherwise the keychain under auth_ref ("none" = no key).
func (s *Server) endpointKey(ep storepkg.InferenceEndpoint) (string, error) {
	if ep.BaseURL == s.cfg.InferenceURL && s.cfg.InferenceAPIKey != "" {
		return s.cfg.InferenceAPIKey, nil
	}
	if ep.AuthRef == endpointNone {
		return "", nil
	}
	v, err := s.keychain.Get(ep.AuthRef)
	if err == errKeychainNotFound {
		return "", errInvalid(fmt.Sprintf("endpoint %q has no stored API key: set it in settings", ep.Name))
	}
	if err != nil {
		return "", errInvalid(fmt.Sprintf("endpoint %q: the OS keychain is unavailable (%v)", ep.Name, err))
	}
	return v, nil
}

// endpointKeyBestEffort is the probe's key: the resolved key when
// available, "" otherwise (the probe may be unauthenticated; the turn's
// key resolution is the strict one).
func (s *Server) endpointKeyBestEffort(ep storepkg.InferenceEndpoint) string {
	k, err := s.endpointKey(ep)
	if err != nil {
		return ""
	}
	return k
}

// probeModels GETs the endpoint's model list. The path rule is documented,
// never both: a base URL ending in /v1 or /v1beta/openai (Google Gemini's
// OpenAI-compatible endpoint) probes {base}/models; anything else probes
// {base}/v1/models. The endpoint's key rides as the Authorization header
// (or x-api-key + anthropic-version for api.anthropic.com).
func (s *Server) probeModels(ctx context.Context, baseURL, key string) ([]string, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	var probeURL string
	if strings.HasSuffix(u, "/v1") || strings.HasSuffix(u, "/v1beta/openai") {
		probeURL = u + "/models"
	} else {
		probeURL = u + "/v1/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return nil, err
	}
	if key != "" {
		if parsed, err := url.Parse(u); err == nil && strings.EqualFold(parsed.Hostname(), "api.anthropic.com") {
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("probe returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("probe response is not a models list: %w", err)
	}
	ids := make([]string, 0, len(out.Data))
	seen := map[string]bool{}
	for _, d := range out.Data {
		if d.ID != "" && !seen[d.ID] {
			seen[d.ID] = true
			ids = append(ids, d.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// refreshProbe probes one endpoint and stores the result (success or
// failure — the picker shows both, never a silent empty).
func (s *Server) refreshProbe(ctx context.Context, ep storepkg.InferenceEndpoint) probeResult {
	models, err := s.probeModels(ctx, ep.BaseURL, s.endpointKeyBestEffort(ep))
	now := time.Now().UTC()
	res := probeResult{At: now.Format(time.RFC3339), probedAt: now}
	if err != nil {
		res.Err = err.Error()
	} else {
		res.Models = models
	}
	s.probeMu.Lock()
	s.probeSeq++
	res.seq = s.probeSeq
	s.probes[agentInferenceBase(ep.BaseURL)] = res
	s.probeMu.Unlock()
	if res.Err != "" && s.probeRetryPoke != nil {
		select {
		case s.probeRetryPoke <- struct{}{}:
		default:
		}
	}
	return res
}

// probeAllEndpoints probes every live endpoint at startup (the picker's
// initial state). A failure is stored (loud in the picker) and evented —
// never a silent empty, never a startup block.
func (s *Server) probeAllEndpoints(ctx context.Context) {
	for _, ep := range s.store.ListEndpoints() {
		if ep.ArchivedAt != nil {
			continue
		}
		res := s.refreshProbe(ctx, ep)
		if res.Err != "" {
			s.event("endpoint.probe_failed", eventRefs{}, map[string]any{"endpoint": ep.ID, "error": res.Err})
		}
	}
}

var defaultEndpointProbeRetryBackoff = []time.Duration{
	5 * time.Second,
	10 * time.Second,
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
	// The steady state for an endpoint that stays down: a decommissioned or
	// mistyped endpoint is still checked, but not once a minute for ever.
	5 * time.Minute,
}

func (s *Server) hasFailedEndpointProbe() bool {
	for _, ep := range s.store.ListEndpoints() {
		if ep.ArchivedAt != nil {
			continue
		}
		if r, ok := s.lastProbe(ep.BaseURL); ok && r.Err != "" {
			return true
		}
	}
	return false
}

// probeFailedEndpoints re-probes only live endpoints whose last probe failed.
// It returns how many endpoints still have a probe error after this pass.
func (s *Server) probeFailedEndpoints(ctx context.Context) int {
	remaining := 0
	for _, ep := range s.store.ListEndpoints() {
		if ctx.Err() != nil {
			return remaining
		}
		if ep.ArchivedAt != nil {
			continue
		}
		prev, ok := s.lastProbe(ep.BaseURL)
		if !ok || prev.Err == "" {
			continue
		}
		res := s.refreshProbe(ctx, ep)
		if res.Err != "" {
			remaining++
		} else {
			s.event("endpoint.probe_recovered", eventRefs{}, map[string]any{"endpoint": ep.ID, "models": len(res.Models)})
		}
	}
	return remaining
}

// startEndpointProbeRecovery launches a background recovery loop that retries
// failed endpoint probes (for example when workbench-server starts before a
// co-located LiteLLM container is listening after a host reboot). When all
// endpoints are healthy it parks idle with zero network traffic until a probe
// records an error.
func (s *Server) startEndpointProbeRecovery(intervals ...time.Duration) {
	backoff := intervals
	if len(backoff) == 0 {
		backoff = defaultEndpointProbeRetryBackoff
	}
	ctx := s.bgContext()
	s.probeRecoveryWG.Add(1)
	go func() {
		defer s.probeRecoveryWG.Done()
		s.runEndpointProbeRecovery(ctx, backoff)
	}()
}

func (s *Server) runEndpointProbeRecovery(ctx context.Context, backoff []time.Duration) {
	step := 0
	// announced: this failure episode has already logged that the backoff
	// ran out. One event per episode — not one per retry, which would fill
	// the log, and not none, which would make the long retry silent.
	announced := false
	for {
		if ctx.Err() != nil {
			return
		}
		if !s.hasFailedEndpointProbe() {
			step = 0
			announced = false
			select {
			case <-ctx.Done():
				return
			case <-s.probeRetryPoke:
				continue
			}
		}
		wait := backoff[step]
		if step+1 < len(backoff) {
			step++
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		remaining := s.probeFailedEndpoints(ctx)
		if remaining == 0 {
			step = 0
			announced = false
			continue
		}
		if !announced && step == len(backoff)-1 && wait == backoff[len(backoff)-1] {
			announced = true
			s.event("endpoint.probe_still_failing", eventRefs{}, map[string]any{
				"endpoints":     remaining,
				"retry_every_s": int(wait.Seconds()),
			})
		}
	}
}

// lastProbe returns the endpoint's last-known probe (the picker's state).
// Keys are normalized (agentInferenceBase) so a `/v1`-suffixed base and
// its bare root name the same cache entry.
func (s *Server) lastProbe(baseURL string) (probeResult, bool) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	r, ok := s.probes[agentInferenceBase(baseURL)]
	return r, ok
}

// probedModelsContain reports whether the endpoint's last-known probe
// lists the model (the Task 9.4 "if empty, the probe is the list" rule).
func (s *Server) probedModelsContain(baseURL, model string) bool {
	r, ok := s.lastProbe(baseURL)
	if !ok || r.Err != "" {
		return false
	}
	return slicesContains(r.Models, model)
}

func slicesContains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// --- the REST surface ---------------------------------------------------------

// endpointView is the sanitized endpoint: the row (auth_ref is an account
// name, not a secret) plus the last-known probe. The key is in no view,
// no event, no log line.
type endpointView struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	BaseURL    string   `json:"base_url"`
	AuthRef    string   `json:"auth_ref"`
	CreatedAt  string   `json:"created_at"`
	ArchivedAt *string  `json:"archived_at"`
	Models     []string `json:"models"`
	ProbeErr   *string  `json:"probe_error"`
	ProbedAt   *string  `json:"probed_at"`
}

// pickerModels is the endpoint's model list for the picker (Task 9.4):
// the probe filtered by the env model list when set; the raw probe when
// the env list is empty ("if empty, the probe is the list").
func (s *Server) pickerModels(baseURL string) []string {
	r, ok := s.lastProbe(baseURL)
	if !ok || r.Err != "" {
		return []string{}
	}
	if len(s.cfg.Models) == 0 {
		return r.Models
	}
	out := []string{}
	for _, m := range r.Models {
		if slicesContains(s.cfg.Models, m) {
			out = append(out, m)
		}
	}
	return out
}

func (s *Server) endpointView(ep storepkg.InferenceEndpoint) endpointView {
	v := endpointView{
		ID: ep.ID, Name: ep.Name, BaseURL: ep.BaseURL, AuthRef: ep.AuthRef,
		CreatedAt: ep.CreatedAt, ArchivedAt: ep.ArchivedAt, Models: []string{},
	}
	if r, ok := s.lastProbe(ep.BaseURL); ok {
		if r.Err != "" {
			v.ProbeErr = &r.Err
		} else {
			v.Models = s.pickerModels(ep.BaseURL)
		}
		v.ProbedAt = &r.At
	}
	return v
}

// handleGetEndpoint serves GET /api/v1/endpoints/{id}: the single
// sanitized view (the key is in no view, no event, no log line).
func (s *Server) handleGetEndpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ep, ok := s.store.GetEndpoint(id)
	if !ok {
		mapAPIError(w, errNotFound("endpoint "+id))
		return
	}
	writeJSON(w, http.StatusOK, s.endpointView(ep))
}

// handleListEndpoints serves GET /api/v1/endpoints: the live endpoints
// (archived rows are not listed — the picker offers no dead choices),
// each with its last-known model probe (an unreachable endpoint is loud
// in its probe_error, the others still listed).
func (s *Server) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	out := []endpointView{}
	for _, ep := range s.store.ListEndpoints() {
		if ep.ArchivedAt != nil {
			continue
		}
		out = append(out, s.endpointView(ep))
	}
	writeJSON(w, http.StatusOK, out)
}

type createEndpointRequest struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

// handleCreateEndpoint serves POST /api/v1/endpoints. The key (when given)
// is written to the OS keychain under the base URL's account; a keychain
// fault refuses the create (500, no row) — the key is never stored
// anywhere else, so a silent "saved without the key" would be a lie.
func (s *Server) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	var req createEndpointRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	name := strings.TrimSpace(req.Name)
	baseURL := strings.TrimSpace(req.BaseURL)
	if name == "" {
		mapAPIError(w, errInvalid("name is required"))
		return
	}
	if err := validateEndpointURL(baseURL); err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	authRef := endpointNone
	if apiKey != "" {
		account := inferenceKeyAccount(baseURL)
		if err := s.keychain.Set(account, apiKey); err != nil {
			mapAPIError(w, errInternal(fmt.Sprintf("could not store the key in the OS keychain: %v; the key was NOT saved", err)))
			return
		}
		authRef = account
	}
	ep, err := s.store.CreateEndpoint(storepkg.InferenceEndpoint{
		Name: name, BaseURL: baseURL, AuthRef: authRef,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("endpoint.created", eventRefs{}, map[string]any{"endpoint": ep.ID, "name": ep.Name, "base_url": ep.BaseURL, "auth_ref": ep.AuthRef})
	s.refreshProbe(r.Context(), ep)
	writeJSON(w, http.StatusCreated, s.endpointView(ep))
}

type updateEndpointRequest struct {
	Name    *string `json:"name"`
	BaseURL *string `json:"base_url"`
	APIKey  *string `json:"api_key"`
}

// handleUpdateEndpoint serves PATCH /api/v1/endpoints/{id}. api_key
// non-empty writes the keychain under the (possibly new) base URL's
// account; api_key "" clears it (auth_ref "none", the old entry deleted);
// api_key omitted leaves auth_ref untouched. A base URL change without a
// new key keeps the old account (the key is still found under it) — the
// operator's intent is not guessed.
func (s *Server) handleUpdateEndpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ep, ok := s.store.GetEndpoint(id)
	if !ok {
		mapAPIError(w, errNotFound("endpoint "+id))
		return
	}
	if ep.ArchivedAt != nil {
		mapAPIError(w, errConflict("endpoint "+id+" is archived"))
		return
	}
	var req updateEndpointRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	if req.Name == nil && req.BaseURL == nil && req.APIKey == nil {
		mapAPIError(w, errInvalid("nothing to update: pass name, base_url, or api_key"))
		return
	}
	if req.Name != nil {
		if strings.TrimSpace(*req.Name) == "" {
			mapAPIError(w, errInvalid("name must not be empty"))
			return
		}
		ep.Name = strings.TrimSpace(*req.Name)
	}
	if req.BaseURL != nil {
		if err := validateEndpointURL(strings.TrimSpace(*req.BaseURL)); err != nil {
			mapAPIError(w, errInvalid(err.Error()))
			return
		}
		ep.BaseURL = strings.TrimSpace(*req.BaseURL)
	}
	if req.APIKey != nil {
		key := strings.TrimSpace(*req.APIKey)
		if key != "" {
			account := inferenceKeyAccount(ep.BaseURL)
			if err := s.keychain.Set(account, key); err != nil {
				mapAPIError(w, errInternal(fmt.Sprintf("could not store the key in the OS keychain: %v; the key was NOT saved", err)))
				return
			}
			ep.AuthRef = account
		} else {
			if ep.AuthRef != endpointNone {
				if err := s.keychain.Delete(ep.AuthRef); err != nil {
					s.event("endpoint.key_delete_failed", eventRefs{}, map[string]any{"endpoint": ep.ID, "error": err.Error()})
				}
			}
			ep.AuthRef = endpointNone
		}
	}
	if err := s.store.UpdateEndpoint(ep); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("endpoint.updated", eventRefs{}, map[string]any{"endpoint": ep.ID, "name": ep.Name, "base_url": ep.BaseURL, "auth_ref": ep.AuthRef})
	s.refreshProbe(r.Context(), ep)
	writeJSON(w, http.StatusOK, s.endpointView(ep))
}

// handleArchiveEndpoint serves DELETE /api/v1/endpoints/{id}: a soft
// delete. Threads still pointing at it fail loudly on their next turn
// (the selector names the archived endpoint) — never a silent re-point.
func (s *Server) handleArchiveEndpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ep, ok := s.store.GetEndpoint(id)
	if !ok {
		mapAPIError(w, errNotFound("endpoint "+id))
		return
	}
	if err := s.store.ArchiveEndpoint(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("endpoint.archived", eventRefs{}, map[string]any{"endpoint": ep.ID, "name": ep.Name})
	ep2, _ := s.store.GetEndpoint(id)
	writeJSON(w, http.StatusOK, s.endpointView(ep2))
}

// handleProbeEndpoint serves GET /api/v1/endpoints/{id}/models: the
// picker's refresh. It probes now and returns the list; an unreachable
// endpoint is a loud 502 naming the failure (the list endpoint carries
// the same failure as probe_error).
func (s *Server) handleProbeEndpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ep, ok := s.store.GetEndpoint(id)
	if !ok {
		mapAPIError(w, errNotFound("endpoint "+id))
		return
	}
	if ep.ArchivedAt != nil {
		mapAPIError(w, errConflict("endpoint "+id+" is archived"))
		return
	}
	res := s.refreshProbe(r.Context(), ep)
	if res.Err != "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"endpoint_id": id, "error": res.Err})
		return
	}
	// The picker's list: the probe filtered by the env model list when
	// set (the same list the picker shows and model validation checks).
	writeJSON(w, http.StatusOK, map[string]any{"endpoint_id": id, "models": s.pickerModels(ep.BaseURL), "probed_at": res.At})
}

const (
	endpointTestTimeout   = 15 * time.Second
	endpointTestMaxTokens = 16
	endpointTestPrompt    = "Reply with ok."
)

type testEndpointRequest struct {
	Model string `json:"model"`
}

type testEndpointResponse struct {
	OK        bool   `json:"ok"`
	Model     string `json:"model"`
	Reply     string `json:"reply,omitempty"`
	Error     string `json:"error,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
}

// handleTestEndpoint serves POST /api/v1/endpoints/{id}/test: an explicit,
// bounded 1-turn chat-completion check (max_tokens: 16, strict 15s timeout).
// Never auto-called on endpoint create/update so cloud API keys are never
// unexpectedly charged; only invoked on explicit user action.
func (s *Server) handleTestEndpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ep, ok := s.store.GetEndpoint(id)
	if !ok {
		mapAPIError(w, errNotFound("endpoint "+id))
		return
	}
	if ep.ArchivedAt != nil {
		mapAPIError(w, errConflict("endpoint "+id+" is archived"))
		return
	}
	var req testEndpointRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				mapAPIError(w, errTooLarge(fmt.Sprintf("request body exceeds %d bytes", maxJSONBodyBytes)))
				return
			}
			mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), endpointTestTimeout)
	defer cancel()

	model := strings.TrimSpace(req.Model)
	if model == "" {
		models := s.pickerModels(ep.BaseURL)
		if len(models) == 0 {
			if _, probed := s.lastProbe(ep.BaseURL); !probed {
				s.refreshProbe(ctx, ep)
				models = s.pickerModels(ep.BaseURL)
			}
		}
		if len(models) == 0 {
			models = s.endpointKnownModels(ep.BaseURL)
		}
		model = pickBestChatModel(models)
	}
	if model == "" {
		writeJSON(w, http.StatusOK, testEndpointResponse{
			OK:    false,
			Error: "no model available for endpoint; pass model or refresh models first",
		})
		return
	}

	key, err := s.endpointKey(ep)
	if err != nil {
		writeJSON(w, http.StatusOK, testEndpointResponse{
			OK:    false,
			Model: model,
			Error: err.Error(),
		})
		return
	}

	start := time.Now()
	reply, err := s.testEndpointCompletion(ctx, ep.BaseURL, key, model)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, testEndpointResponse{
			OK:        false,
			Model:     model,
			Error:     err.Error(),
			LatencyMs: latencyMs,
		})
		return
	}
	writeJSON(w, http.StatusOK, testEndpointResponse{
		OK:        true,
		Model:     model,
		Reply:     reply,
		LatencyMs: latencyMs,
	})
}

func (s *Server) testEndpointCompletion(ctx context.Context, baseURL, key, model string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	isAnthropic := false
	if parsed, err := url.Parse(u); err == nil && strings.EqualFold(parsed.Hostname(), "api.anthropic.com") {
		isAnthropic = true
	}

	var targetURL string
	var payload map[string]any
	if isAnthropic {
		if strings.HasSuffix(u, "/v1") {
			targetURL = u + "/messages"
		} else {
			targetURL = u + "/v1/messages"
		}
		payload = map[string]any{
			"model":      model,
			"max_tokens": endpointTestMaxTokens,
			"messages":   []map[string]string{{"role": "user", "content": endpointTestPrompt}},
		}
	} else {
		if strings.HasSuffix(u, "/v1") || strings.HasSuffix(u, "/v1beta/openai") {
			targetURL = u + "/chat/completions"
		} else {
			targetURL = u + "/v1/chat/completions"
		}
		payload = map[string]any{
			"model":      model,
			"max_tokens": endpointTestMaxTokens,
			"stream":     false,
			"messages":   []map[string]string{{"role": "user", "content": endpointTestPrompt}},
		}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if isAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
	} else if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	client := &http.Client{Timeout: endpointTestTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("endpoint returned %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", fmt.Errorf("read completion response: %w", err)
	}
	if isAnthropic {
		var out struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("invalid completion response: %w", err)
		}
		var parts []string
		for _, c := range out.Content {
			if strings.TrimSpace(c.Text) != "" {
				parts = append(parts, strings.TrimSpace(c.Text))
			}
		}
		if len(parts) == 0 {
			return "", fmt.Errorf("endpoint returned empty completion content")
		}
		return strings.Join(parts, "\n"), nil
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("invalid completion response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("endpoint returned no completion choices")
	}
	msg := out.Choices[0].Message
	if text := strings.TrimSpace(msg.Content); text != "" {
		return text, nil
	}
	if reasoning := strings.TrimSpace(msg.ReasoningContent); reasoning != "" {
		return reasoning, nil
	}
	if reasoning := strings.TrimSpace(msg.Reasoning); reasoning != "" {
		return reasoning, nil
	}
	return "", fmt.Errorf("endpoint returned empty completion content")
}

// validateEndpointURL is the create/update base_url gate: an absolute
// http(s) URL (a relative path or a file:// is a misconfiguration the
// operator should see before the probe runs).
func validateEndpointURL(baseURL string) error {
	if baseURL == "" {
		return fmt.Errorf("base_url is required")
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("base_url is not a valid URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("base_url must be an http(s) URL, got %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("base_url must include a host, got %q", baseURL)
	}
	return nil
}
