// Fleet Lane Capacity API: GET /api/v1/lanes/capacity reports the configured
// local inference lanes (KWS fleet), how many slots each has, which running
// threads currently occupy them, and (when configured via board.metrics) live
// per-lane and per-sublane telemetry scraped from Strata or llama.cpp backends.
//
// Lane metadata comes from, in order:
//
//  1. HIRDFORGE_WORKBENCH_LANES_FILE — a YAML or JSON file with
//     lanes: [{name, host, card, slots, window_per_slot, state,
//     board: {kind, health, metrics}, aliases: [{name}]}].
//  2. The built-in fleet defaults (swarm1/cyber1/swarm2/cyber2/clem) with
//     neutral host labels and no baked-in private URLs.
//
// Occupancy is counted from the server's live running-session registry: the
// registry is snapshotted under hostMu (never held across SQLite I/O), then
// each thread's session/model/tomte is resolved from the store. A thread whose
// model maps to a configured lane (via the lane's id or its aliases) counts
// against that lane; a model that matches no configured lane (a cloud model)
// is skipped, so total_used/total_max stay a clean local-fleet picture.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	"gopkg.in/yaml.v3"
)

// envLanesFile names the optional lanes metadata file.
const envLanesFile = "HIRDFORGE_WORKBENCH_LANES_FILE"

// laneFleetFallbackPaths are probed (in order) when the env var is unset:
// operator-local fleet metadata is discovered at a neutral system path so no
// fixed home-path or private hostname is baked into the binary.
var laneFleetFallbackPaths = []string{
	"/opt/agent-layer/lanes/lanes.yaml",
}

// defaultKWSLanes is the built-in fleet used when no lanes file is readable.
// Host names are neutral and MetricsURL is empty; live scraping activates
// automatically whenever HIRDFORGE_WORKBENCH_LANES_FILE defines board.metrics.
func defaultKWSLanes() []laneSpec {
	return []laneSpec{
		{Name: "swarm1", Host: "host-a", Card: "RTX 3090 24 GB", MaxSlots: 4, WindowPerSlot: 262144, State: "up"},
		{Name: "cyber1", Host: "host-b", Card: "RTX PRO 4000 24 GB", MaxSlots: 4, WindowPerSlot: 262144, State: "up"},
		{Name: "swarm2", Host: "host-b", Card: "RTX 5060 Ti 16 GB", MaxSlots: 2, WindowPerSlot: 131072, State: "up"},
		{Name: "cyber2", Host: "host-c", Card: "Radeon AI PRO R9700 32 GB", MaxSlots: 1, WindowPerSlot: 524288, State: "up"},
		{Name: "clem", Host: "host-c", Card: "RTX 3060 12 GB", MaxSlots: 1, WindowPerSlot: 128000, State: "up"},
	}
}

// laneBoard holds the optional `board:` block of a lane entry in lanes.yaml.
type laneBoard struct {
	Kind    string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Health  string `json:"health,omitempty" yaml:"health,omitempty"`
	Metrics string `json:"metrics,omitempty" yaml:"metrics,omitempty"`
}

// laneSpec is one configured lane (the file or built-in row shape).
type laneSpec struct {
	Name          string   `json:"name"`
	Host          string   `json:"host"`
	Card          string   `json:"card"`
	MaxSlots      int      `json:"max_slots"`
	WindowPerSlot int      `json:"window_per_slot"`
	State         string   `json:"state"`
	Aliases       []string `json:"aliases"`
	BoardKind     string   `json:"board_kind,omitempty"`
	HealthURL     string   `json:"health_url,omitempty"`
	MetricsURL    string   `json:"metrics_url,omitempty"`
}

// laneAlias is one entry of a file lane's aliases: [{name, ...}] or a plain
// string scalar (e.g. aliases: [a, b]).
type laneAlias struct {
	Name string `json:"name" yaml:"name"`
}

// UnmarshalYAML accepts either a mapping ({name: ..., opencode_display: ...})
// or a plain string scalar (e.g. inline flow list aliases: [a, b]).
func (a *laneAlias) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		a.Name = s
		return nil
	}
	var raw struct {
		Name string `yaml:"name"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	a.Name = raw.Name
	return nil
}

// lanesFileDoc is the lanes file body: lanes: [...] (YAML or JSON).
type lanesFileDoc struct {
	Lanes []lanesFileDocLane `json:"lanes" yaml:"lanes"`
}

// lanesFileDocLane is one lane row of the lanes file (YAML `slots`, not the
// internal MaxSlots spelling).
type lanesFileDocLane struct {
	Name          string      `json:"name" yaml:"name"`
	Host          string      `json:"host" yaml:"host"`
	Card          string      `json:"card" yaml:"card"`
	Slots         int         `json:"slots" yaml:"slots"`
	WindowPerSlot int         `json:"window_per_slot" yaml:"window_per_slot"`
	State         string      `json:"state" yaml:"state"`
	Board         *laneBoard  `json:"board,omitempty" yaml:"board,omitempty"`
	Aliases       []laneAlias `json:"aliases" yaml:"aliases"`
}

// laneOccupant is one thread currently holding a slot on a lane.
// TomteID/TomteName ride omitempty: only Tomte-kind occupants carry them and
// every consumer (laneCapacityApi.ts, LaneTelemetryWidget.tsx) treats them as
// optional.
type laneOccupant struct {
	ThreadID  string `json:"thread_id"`
	Title     string `json:"title"`
	Kind      string `json:"kind"`
	TomteID   string `json:"tomte_id,omitempty"`
	TomteName string `json:"tomte_name,omitempty"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
}

// laneSublaneTelemetry is the live state of one KV/inference slot on a lane.
type laneSublaneTelemetry struct {
	Slot         int           `json:"slot"`
	State        string        `json:"state"` // "idle"|"prefill"|"decode"|"processing"
	HeldTokens   int           `json:"held_tokens"`
	WindowTokens int           `json:"window_tokens"`
	TokS         float64       `json:"tok_s,omitempty"`
	Occupant     *laneOccupant `json:"occupant,omitempty"`
}

// laneTelemetry carries live engine and hardware metrics for one lane.
type laneTelemetry struct {
	Reachable      bool                   `json:"reachable"`
	EngineKind     string                 `json:"engine_kind,omitempty"`
	Model          string                 `json:"model,omitempty"`
	LiveState      string                 `json:"live_state,omitempty"`
	TokS           float64                `json:"tok_s,omitempty"`
	TokSMean       float64                `json:"tok_s_mean,omitempty"`
	LastTokS       float64                `json:"last_tok_s,omitempty"`
	PrefillTokS    float64                `json:"prefill_tok_s,omitempty"`
	TokSHistory    []float64              `json:"tok_s_history,omitempty"`
	KVReusePct     *float64               `json:"kv_reuse_pct,omitempty"`
	MTPAcceptPct   *float64               `json:"mtp_accept_pct,omitempty"`
	GPUUtilPct     *float64               `json:"gpu_util_pct,omitempty"`
	GPUMemUsedMiB  *int                   `json:"gpu_mem_used_mib,omitempty"`
	GPUMemTotalMiB *int                   `json:"gpu_mem_total_mib,omitempty"`
	GPUTempC       *float64               `json:"gpu_temp_c,omitempty"`
	GPUPowerW      *float64               `json:"gpu_power_w,omitempty"`
	GPUPowerLimitW *float64               `json:"gpu_power_limit_w,omitempty"`
	Queued         int                    `json:"queued,omitempty"`
	Sublanes       []laneSublaneTelemetry `json:"sublanes"`
}

// laneCapacityView is one lane in the response.
type laneCapacityView struct {
	ID            string         `json:"id"`
	Host          string         `json:"host"`
	Card          string         `json:"card"`
	MaxSlots      int            `json:"max_slots"`
	UsedSlots     int            `json:"used_slots"`
	FreeSlots     int            `json:"free_slots"`
	Overbooked    bool           `json:"overbooked"`
	State         string         `json:"state"`
	WindowPerSlot int            `json:"window_per_slot,omitempty"`
	Occupants     []laneOccupant `json:"occupants"`
	Telemetry     *laneTelemetry `json:"telemetry,omitempty"`
}

// lanesCapacityResponse is the GET /api/v1/lanes/capacity body.
type lanesCapacityResponse struct {
	Lanes     []laneCapacityView `json:"lanes"`
	TotalUsed int                `json:"total_used"`
	TotalMax  int                `json:"total_max"`
	FleetTokS float64            `json:"fleet_tok_s,omitempty"`
	UpdatedAt string             `json:"updated_at"`
}

// --- lanes file loading ---------------------------------------------------------

// loadLaneSpecs resolves the lane metadata: the env file when set, else the
// first readable fallback path, else the built-in fleet defaults. A file that
// is set but unreadable or malformed is a loud error (never a silent fallback
// to defaults — the operator asked for that file); only the "no file
// configured and none found at the fallback paths" case falls back cleanly.
func loadLaneSpecs() ([]laneSpec, error) {
	if p := strings.TrimSpace(os.Getenv(envLanesFile)); p != "" {
		return loadLaneSpecsFromFile(p)
	}
	for _, p := range laneFleetFallbackPaths {
		if _, err := os.Stat(p); err == nil {
			specs, err := loadLaneSpecsFromFile(p)
			if err == nil {
				return specs, nil
			}
			// An unreadable or malformed fallback file is not fatal: log a
			// warning and fall through to the next path, then built-in defaults.
			log.Printf("lanes_capacity: fallback lanes file %s failed to load (%v); falling back to built-in defaults", p, err)
		}
	}
	return defaultKWSLanes(), nil
}

func loadLaneSpecsFromFile(path string) ([]laneSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var doc lanesFileDoc
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
			return nil, fmt.Errorf("parse lanes JSON %s: %w", path, err)
		}
	} else {
		if err := parseLanesYAML(trimmed, &doc); err != nil {
			return nil, fmt.Errorf("parse lanes YAML %s: %w", path, err)
		}
	}
	if len(doc.Lanes) == 0 {
		return nil, fmt.Errorf("lanes file %s contains no lanes", path)
	}
	out := make([]laneSpec, 0, len(doc.Lanes))
	for _, l := range doc.Lanes {
		name := strings.TrimSpace(l.Name)
		if name == "" {
			return nil, fmt.Errorf("lanes file %s contains a lane without a name", path)
		}
		spec := laneSpec{
			Name: name, Host: strings.TrimSpace(l.Host), Card: strings.TrimSpace(l.Card),
			MaxSlots: l.Slots, WindowPerSlot: l.WindowPerSlot, State: strings.TrimSpace(l.State),
		}
		if l.Board != nil {
			spec.BoardKind = strings.ToLower(strings.TrimSpace(l.Board.Kind))
			spec.HealthURL = strings.TrimSpace(l.Board.Health)
			spec.MetricsURL = strings.TrimSpace(l.Board.Metrics)
		}
		if spec.MaxSlots <= 0 {
			return nil, fmt.Errorf("lane %q: slots must be a positive integer (got %d)", name, l.Slots)
		}
		if spec.State == "" {
			spec.State = "up"
		}
		for _, a := range l.Aliases {
			if a := strings.TrimSpace(a.Name); a != "" {
				spec.Aliases = append(spec.Aliases, a)
			}
		}
		out = append(out, spec)
	}
	return out, nil
}

// --- lanes.yaml parser ----------------------------------------------------------
//
// Uses gopkg.in/yaml.v3 directly so real-world lanes.yaml files with nested
// blocks (`notes:` bullet lists, `litellm:`, `opencode:`, `board.gpu` flow
// maps, `aliases[].opencode_display`, comments, multiline strings) parse
// cleanly without clobbering top-level lane fields.

func parseLanesYAML(src string, doc *lanesFileDoc) error {
	if err := yaml.Unmarshal([]byte(src), doc); err != nil {
		return err
	}
	return nil
}

// --- live metrics scraper & 1.5s cache ------------------------------------------

const (
	laneMetricsHTTPTimeout  = 900 * time.Millisecond
	laneMetricsMaxBodyBytes = 256 * 1024
	laneMaxHistoryPoints    = 60
	laneMaxSynthesizedSlots = 64
	laneCacheMaxEntries     = 128
)

// laneTelemetryCacheTTL controls how long scraped lane metrics are cached.
// Package-level var so tests can adjust or verify cache expiry cleanly.
var laneTelemetryCacheTTL = 1500 * time.Millisecond

// laneMetricsClient is shared across scrapes for keep-alive reuse with a strict
// per-request timeout so slow or unreachable inference hosts never block.
var laneMetricsClient = &http.Client{
	Timeout: laneMetricsHTTPTimeout,
}

type scrapedSlot struct {
	Slot         int
	State        string
	HeldTokens   int
	WindowTokens int
	TokS         float64
}

type scrapedLaneMetrics struct {
	Reachable      bool
	EngineKind     string
	Model          string
	MaxContext     int
	LiveState      string
	TokS           float64
	TokSMean       float64
	LastTokS       float64
	PrefillTokS    float64
	TokSHistory    []float64
	KVReusePct     *float64
	MTPAcceptPct   *float64
	GPUUtilPct     *float64
	GPUMemUsedMiB  *int
	GPUMemTotalMiB *int
	GPUTempC       *float64
	GPUPowerW      *float64
	GPUPowerLimitW *float64
	Queued         int
	Slots          []scrapedSlot
}

type laneCacheEntry struct {
	fetchedAt time.Time
	result    scrapedLaneMetrics
}

type laneInFlight struct {
	done   chan struct{}
	result scrapedLaneMetrics
}

type laneMetricsCache struct {
	mu       sync.Mutex
	entries  map[string]laneCacheEntry
	inFlight map[string]*laneInFlight
}

var globalLaneMetricsCache = &laneMetricsCache{
	entries:  map[string]laneCacheEntry{},
	inFlight: map[string]*laneInFlight{},
}

func resetLaneTelemetryCache() {
	globalLaneMetricsCache.mu.Lock()
	globalLaneMetricsCache.entries = map[string]laneCacheEntry{}
	globalLaneMetricsCache.inFlight = map[string]*laneInFlight{}
	globalLaneMetricsCache.mu.Unlock()
}

func (c *laneMetricsCache) getOrScrape(ctx context.Context, kind, metricsURL string) scrapedLaneMetrics {
	key := kind + "\x00" + metricsURL
	now := time.Now()
	c.mu.Lock()
	if ent, ok := c.entries[key]; ok && now.Sub(ent.fetchedAt) < laneTelemetryCacheTTL {
		res := ent.result
		c.mu.Unlock()
		return res
	}
	if call, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.result
		case <-ctx.Done():
			return scrapedLaneMetrics{Reachable: false, EngineKind: kind}
		}
	}
	call := &laneInFlight{done: make(chan struct{})}
	c.inFlight[key] = call
	c.mu.Unlock()

	// Scrape under a detached timeout so one cancelled caller does not abort
	// a shared in-flight fetch for peer callers, while still bounded to 900ms.
	scrapeCtx, cancel := context.WithTimeout(context.Background(), laneMetricsHTTPTimeout)
	res := scrapeLaneBackend(scrapeCtx, kind, metricsURL)
	cancel()

	call.result = res
	close(call.done)

	c.mu.Lock()
	delete(c.inFlight, key)
	if len(c.entries) >= laneCacheMaxEntries {
		cutoff := time.Now().Add(-laneTelemetryCacheTTL)
		for k, v := range c.entries {
			if v.fetchedAt.Before(cutoff) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= laneCacheMaxEntries {
			c.entries = map[string]laneCacheEntry{}
		}
	}
	c.entries[key] = laneCacheEntry{fetchedAt: time.Now(), result: res}
	c.mu.Unlock()
	return res
}

func isAllowedBoardURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func fetchCappedBody(ctx context.Context, targetURL string) ([]byte, error) {
	if !isAllowedBoardURL(targetURL) {
		return nil, fmt.Errorf("invalid board URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := laneMetricsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, laneMetricsMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func scrapeLaneBackend(ctx context.Context, kind, metricsURL string) scrapedLaneMetrics {
	kind = strings.ToLower(strings.TrimSpace(kind))
	raw, err := fetchCappedBody(ctx, metricsURL)
	if err != nil {
		return scrapedLaneMetrics{Reachable: false, EngineKind: kind}
	}
	trimmed := strings.TrimSpace(string(raw))
	switch kind {
	case "strata":
		return parseStrataMetrics(raw)
	case "llamacpp":
		res := parseLlamaCppMetrics(trimmed)
		if res.Reachable {
			if slots := fetchLlamaCppSlots(ctx, metricsURL); len(slots) > 0 {
				res.Slots = slots
			}
		}
		return res
	default:
		// Auto-detect by payload shape when board.kind is omitted.
		if strings.HasPrefix(trimmed, "{") {
			return parseStrataMetrics(raw)
		}
		res := parseLlamaCppMetrics(trimmed)
		if res.Reachable {
			if slots := fetchLlamaCppSlots(ctx, metricsURL); len(slots) > 0 {
				res.Slots = slots
			}
		}
		return res
	}
}

// --- Strata JSON /metrics parser ------------------------------------------------

type strataMetricsPayload struct {
	Engine struct {
		Model       string   `json:"model"`
		MaxContext  int      `json:"max_context"`
		VRAMFreeMiB *float64 `json:"vram_free_mib"`
	} `json:"engine"`
	Live struct {
		State           string   `json:"state"`
		Queued          int      `json:"queued"`
		TokS            *float64 `json:"tok_s"`
		TokSMean        float64  `json:"tok_s_mean"`
		PrefillTokSMean float64  `json:"prefill_tok_s_mean"`
		Running         int      `json:"running"`
		Slots           []struct {
			Slot         int     `json:"slot"`
			State        string  `json:"state"`
			HeldTokens   int     `json:"held_tokens"`
			WindowTokens int     `json:"window_tokens"`
			TokS         float64 `json:"tok_s"`
		} `json:"slots"`
	} `json:"live"`
	Hardware struct {
		GPUUtil       *float64 `json:"gpu_util"`
		GPUMemUsed    *float64 `json:"gpu_mem_used"`
		GPUMemTotal   *float64 `json:"gpu_mem_total"`
		GPUTemp       *float64 `json:"gpu_temp"`
		GPUPower      *float64 `json:"gpu_power"`
		GPUPowerLimit *float64 `json:"gpu_power_limit"`
	} `json:"hardware"`
	History struct {
		TokS []float64 `json:"tok_s"`
	} `json:"history"`
	Totals struct {
		PromptTokens   float64 `json:"prompt_tokens"`
		Reused         float64 `json:"reused"`
		DraftsOffered  float64 `json:"drafts_offered"`
		DraftsAccepted float64 `json:"drafts_accepted"`
	} `json:"totals"`
	Requests []struct {
		DecodeTokS float64 `json:"decode_tok_s"`
	} `json:"requests"`
}

func parseStrataMetrics(raw []byte) scrapedLaneMetrics {
	var doc strataMetricsPayload
	if err := json.Unmarshal(raw, &doc); err != nil {
		return scrapedLaneMetrics{Reachable: false, EngineKind: "strata"}
	}
	res := scrapedLaneMetrics{
		Reachable:   true,
		EngineKind:  "strata",
		Model:       strings.TrimSpace(doc.Engine.Model),
		MaxContext:  doc.Engine.MaxContext,
		LiveState:   strings.ToLower(strings.TrimSpace(doc.Live.State)),
		TokSMean:    sanitizeNonNegFloat(doc.Live.TokSMean),
		PrefillTokS: sanitizeNonNegFloat(doc.Live.PrefillTokSMean),
		Queued:      max(0, doc.Live.Queued),
	}
	if doc.Live.TokS != nil {
		res.TokS = sanitizeNonNegFloat(*doc.Live.TokS)
	}
	if len(doc.Requests) > 0 && doc.Requests[0].DecodeTokS > 0 {
		res.LastTokS = sanitizeNonNegFloat(doc.Requests[0].DecodeTokS)
	}
	if len(doc.History.TokS) > 0 {
		hist := doc.History.TokS
		if len(hist) > laneMaxHistoryPoints {
			hist = hist[len(hist)-laneMaxHistoryPoints:]
		}
		out := make([]float64, len(hist))
		for i, v := range hist {
			out[i] = sanitizeNonNegFloat(v)
		}
		res.TokSHistory = out
	}
	if doc.Totals.PromptTokens > 0 {
		pct := round2(clampFloat((doc.Totals.Reused/doc.Totals.PromptTokens)*100.0, 0, 100))
		res.KVReusePct = &pct
	}
	if doc.Totals.DraftsOffered > 0 {
		pct := round2(clampFloat((doc.Totals.DraftsAccepted/doc.Totals.DraftsOffered)*100.0, 0, 100))
		res.MTPAcceptPct = &pct
	}
	if doc.Hardware.GPUUtil != nil {
		v := round2(clampFloat(*doc.Hardware.GPUUtil, 0, 100))
		res.GPUUtilPct = &v
	}
	if doc.Hardware.GPUMemUsed != nil || doc.Hardware.GPUMemTotal != nil {
		var maxVal float64
		if doc.Hardware.GPUMemUsed != nil && *doc.Hardware.GPUMemUsed > maxVal {
			maxVal = *doc.Hardware.GPUMemUsed
		}
		if doc.Hardware.GPUMemTotal != nil && *doc.Hardware.GPUMemTotal > maxVal {
			maxVal = *doc.Hardware.GPUMemTotal
		}
		// Strata reports NVML/ROCm VRAM counters in bytes (>= 1 MiB); convert to MiB.
		// If a host already reports MiB (< 1 MiB threshold), preserve as MiB.
		div := 1.0
		if maxVal >= 1024*1024 {
			div = 1024 * 1024
		}
		if doc.Hardware.GPUMemUsed != nil {
			mib := int(math.Round(sanitizeNonNegFloat(*doc.Hardware.GPUMemUsed) / div))
			res.GPUMemUsedMiB = &mib
		}
		if doc.Hardware.GPUMemTotal != nil {
			mib := int(math.Round(sanitizeNonNegFloat(*doc.Hardware.GPUMemTotal) / div))
			res.GPUMemTotalMiB = &mib
		}
	}
	if doc.Hardware.GPUTemp != nil && !math.IsNaN(*doc.Hardware.GPUTemp) && !math.IsInf(*doc.Hardware.GPUTemp, 0) {
		v := round2(*doc.Hardware.GPUTemp)
		res.GPUTempC = &v
	}
	if doc.Hardware.GPUPower != nil {
		v := round2(sanitizeNonNegFloat(*doc.Hardware.GPUPower))
		res.GPUPowerW = &v
	}
	if doc.Hardware.GPUPowerLimit != nil {
		v := round2(sanitizeNonNegFloat(*doc.Hardware.GPUPowerLimit))
		res.GPUPowerLimitW = &v
	}
	for _, sl := range doc.Live.Slots {
		if sl.Slot < 0 || sl.Slot >= laneMaxSynthesizedSlots {
			continue
		}
		st := strings.ToLower(strings.TrimSpace(sl.State))
		if st == "" {
			st = "idle"
		}
		res.Slots = append(res.Slots, scrapedSlot{
			Slot:         sl.Slot,
			State:        st,
			HeldTokens:   max(0, sl.HeldTokens),
			WindowTokens: max(0, sl.WindowTokens),
			TokS:         sanitizeNonNegFloat(sl.TokS),
		})
	}
	return res
}

// --- llama.cpp Prometheus /metrics + sibling /slots parser ----------------------

func parseLlamaCppMetrics(text string) scrapedLaneMetrics {
	res := scrapedLaneMetrics{
		Reachable:  true,
		EngineKind: "llamacpp",
		LiveState:  "idle",
	}
	var processing float64
	foundAny := false
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		if idx := strings.IndexByte(name, '{'); idx >= 0 {
			name = name[:idx]
		}
		val, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		switch name {
		case "llamacpp:predicted_tokens_seconds":
			res.TokS = sanitizeNonNegFloat(val)
			foundAny = true
		case "llamacpp:prompt_tokens_seconds":
			res.PrefillTokS = sanitizeNonNegFloat(val)
			foundAny = true
		case "llamacpp:requests_processing":
			processing = sanitizeNonNegFloat(val)
			foundAny = true
		case "llamacpp:requests_deferred":
			res.Queued = max(0, int(math.Round(sanitizeNonNegFloat(val))))
			foundAny = true
		}
	}
	if !foundAny {
		// If the endpoint returned non-Prometheus text (e.g. an HTML proxy error
		// with 200 OK), mark unreachable rather than reporting fake zeros.
		if !strings.Contains(text, "llamacpp:") {
			res.Reachable = false
			return res
		}
	}
	if processing > 0 {
		res.LiveState = "processing"
	} else {
		res.LiveState = "idle"
	}
	return res
}

func siblingSlotsURL(metricsURL string) string {
	u, err := url.Parse(strings.TrimSpace(metricsURL))
	if err != nil || u == nil || u.Host == "" {
		return ""
	}
	dir := path.Dir(u.Path)
	if dir == "." || dir == "/" {
		u.Path = "/slots"
	} else {
		u.Path = path.Join(dir, "slots")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

type llamaCppSlotRow struct {
	ID            int  `json:"id"`
	IsProcessing  bool `json:"is_processing"`
	NCtx          int  `json:"n_ctx"`
	NPromptTokens int  `json:"n_prompt_tokens"`
	Timings       *struct {
		PredictedPerSecond float64 `json:"predicted_per_second"`
	} `json:"timings,omitempty"`
}

func fetchLlamaCppSlots(ctx context.Context, metricsURL string) []scrapedSlot {
	slotsURL := siblingSlotsURL(metricsURL)
	if slotsURL == "" {
		return nil
	}
	raw, err := fetchCappedBody(ctx, slotsURL)
	if err != nil {
		return nil
	}
	var rows []llamaCppSlotRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil
	}
	out := make([]scrapedSlot, 0, len(rows))
	for _, r := range rows {
		if r.ID < 0 || r.ID >= laneMaxSynthesizedSlots {
			continue
		}
		state := "idle"
		if r.IsProcessing {
			state = "processing"
		}
		var tokS float64
		if r.Timings != nil {
			tokS = sanitizeNonNegFloat(r.Timings.PredictedPerSecond)
		}
		out = append(out, scrapedSlot{
			Slot:         r.ID,
			State:        state,
			HeldTokens:   max(0, r.NPromptTokens),
			WindowTokens: max(0, r.NCtx),
			TokS:         tokS,
		})
	}
	return out
}

func sanitizeNonNegFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return round2(v)
}

func clampFloat(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// round1 clamps NaN/Inf to 0 and rounds telemetry to one decimal place: the
// high-frequency polling wire format never needs 15-digit IEEE floats and the
// UI formats to at most one decimal anyway (NBR payload diet).
func round1(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10) / 10
}

// nbrRound1Ptr rounds one optional telemetry float, preserving nil.
func nbrRound1Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round1(*v)
	return &r
}

// buildLaneTelemetry merges live scraped metrics (if any) with the configured
// slot count and active Workbench occupants so every lane has a complete
// 0..MaxSlots-1 sublane array even when no metrics endpoint is configured.
func buildLaneTelemetry(spec laneSpec, occ []laneOccupant, scraped *scrapedLaneMetrics) *laneTelemetry {
	tel := &laneTelemetry{
		EngineKind: spec.BoardKind,
	}
	defaultWindow := spec.WindowPerSlot
	if scraped != nil {
		tel.Reachable = scraped.Reachable
		if scraped.EngineKind != "" {
			tel.EngineKind = scraped.EngineKind
		}
		if scraped.Reachable {
			tel.Model = scraped.Model
			tel.LiveState = scraped.LiveState
			tel.TokS = round1(scraped.TokS)
			tel.TokSMean = round1(scraped.TokSMean)
			tel.LastTokS = round1(scraped.LastTokS)
			tel.PrefillTokS = round1(scraped.PrefillTokS)
			if len(scraped.TokSHistory) > 0 {
				hist := make([]float64, len(scraped.TokSHistory))
				for i, v := range scraped.TokSHistory {
					hist[i] = round1(v)
				}
				tel.TokSHistory = hist
			}
			tel.KVReusePct = nbrRound1Ptr(scraped.KVReusePct)
			tel.MTPAcceptPct = nbrRound1Ptr(scraped.MTPAcceptPct)
			tel.GPUUtilPct = nbrRound1Ptr(scraped.GPUUtilPct)
			tel.GPUMemUsedMiB = scraped.GPUMemUsedMiB
			tel.GPUMemTotalMiB = scraped.GPUMemTotalMiB
			tel.GPUTempC = nbrRound1Ptr(scraped.GPUTempC)
			tel.GPUPowerW = nbrRound1Ptr(scraped.GPUPowerW)
			tel.GPUPowerLimitW = nbrRound1Ptr(scraped.GPUPowerLimitW)
			tel.Queued = scraped.Queued
			if defaultWindow <= 0 && scraped.MaxContext > 0 {
				defaultWindow = scraped.MaxContext
			}
		}
	}

	slotCount := spec.MaxSlots
	if slotCount < 0 {
		slotCount = 0
	}
	if slotCount > laneMaxSynthesizedSlots {
		slotCount = laneMaxSynthesizedSlots
	}
	if scraped != nil && scraped.Reachable {
		for _, sl := range scraped.Slots {
			if sl.Slot+1 > slotCount && sl.Slot+1 <= laneMaxSynthesizedSlots {
				slotCount = sl.Slot + 1
			}
		}
	}

	sublanes := make([]laneSublaneTelemetry, slotCount)
	for i := 0; i < slotCount; i++ {
		sublanes[i] = laneSublaneTelemetry{
			Slot:         i,
			State:        "idle",
			HeldTokens:   0,
			WindowTokens: defaultWindow,
		}
	}

	hasScrapedSlots := scraped != nil && scraped.Reachable && len(scraped.Slots) > 0
	if hasScrapedSlots {
		for _, sl := range scraped.Slots {
			if sl.Slot < 0 || sl.Slot >= len(sublanes) {
				continue
			}
			sublanes[sl.Slot].State = sl.State
			sublanes[sl.Slot].HeldTokens = sl.HeldTokens
			if sl.WindowTokens > 0 {
				sublanes[sl.Slot].WindowTokens = sl.WindowTokens
			}
			if sl.TokS > 0 {
				sublanes[sl.Slot].TokS = round1(sl.TokS)
			}
		}
		// If the engine reports aggregate live tok/s without per-slot tok/s,
		// split it cleanly across decoding/processing sublanes.
		if tel.TokS > 0 {
			var activeNoTok []int
			for i := range sublanes {
				if (sublanes[i].State == "decode" || sublanes[i].State == "processing") && sublanes[i].TokS == 0 {
					activeNoTok = append(activeNoTok, i)
				}
			}
			if len(activeNoTok) > 0 {
				per := round1(tel.TokS / float64(len(activeNoTok)))
				for _, idx := range activeNoTok {
					sublanes[idx].TokS = per
				}
			}
		}
	}

	// Pair active Workbench occupants onto sublanes: active scraped slots first,
	// then idle slots. When no live slot telemetry is available, mark occupied
	// slots as "processing" so every deployment gets clear sublane occupancy.
	assigned := make([]bool, len(sublanes))
	nextOcc := 0
	for i := range sublanes {
		if nextOcc >= len(occ) {
			break
		}
		if sublanes[i].State != "idle" {
			o := occ[nextOcc]
			sublanes[i].Occupant = &o
			assigned[i] = true
			nextOcc++
		}
	}
	for i := range sublanes {
		if nextOcc >= len(occ) {
			break
		}
		if !assigned[i] {
			o := occ[nextOcc]
			sublanes[i].Occupant = &o
			if !hasScrapedSlots {
				sublanes[i].State = "processing"
			}
			assigned[i] = true
			nextOcc++
		}
	}
	if !tel.Reachable && tel.LiveState == "" {
		if len(occ) > 0 {
			tel.LiveState = "processing"
		} else {
			tel.LiveState = "idle"
		}
	}

	tel.Sublanes = sublanes
	return tel
}

// --- routes ---------------------------------------------------------------------

func (s *Server) registerLaneCapacityRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/lanes/capacity", s.handleLaneCapacity)
}

func (s *Server) handleLaneCapacity(w http.ResponseWriter, r *http.Request) {
	specs, err := loadLaneSpecs()
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	capacity := s.laneCapacityCtx(r.Context(), specs)
	// ?history=0 lets slot-count-only callers (and bandwidth-constrained
	// remotes) skip the 60-point sparkline array entirely.
	if h := strings.TrimSpace(r.URL.Query().Get("history")); h == "0" || strings.EqualFold(h, "false") {
		for i := range capacity.Lanes {
			if capacity.Lanes[i].Telemetry != nil {
				capacity.Lanes[i].Telemetry.TokSHistory = nil
			}
		}
	}
	writeJSON(w, http.StatusOK, capacity)
}

// laneCapacity builds the response using a background context (kept for
// existing internal callers and tests).
func (s *Server) laneCapacity(specs []laneSpec) lanesCapacityResponse {
	return s.laneCapacityCtx(context.Background(), specs)
}

// laneCapacityCtx builds the response: snapshot the running sessions under
// hostMu (never held across store I/O), resolve each thread's lane, scrape any
// configured board.metrics endpoints in parallel (with 1.5s caching), and
// assemble per-lane and per-sublane views.
func (s *Server) laneCapacityCtx(ctx context.Context, specs []laneSpec) lanesCapacityResponse {
	type liveSession struct {
		threadID  string
		sessionID string
	}
	var live []liveSession
	s.hostMu.Lock()
	for tid, sid := range s.runningByThread {
		live = append(live, liveSession{threadID: tid, sessionID: sid})
	}
	s.hostMu.Unlock()

	// Scrape configured metrics endpoints in parallel while resolving occupants.
	scrapedByIndex := make([]*scrapedLaneMetrics, len(specs))
	var scrapeWG sync.WaitGroup
	for i := range specs {
		if strings.TrimSpace(specs[i].MetricsURL) == "" {
			continue
		}
		scrapeWG.Add(1)
		go func(idx int, sp laneSpec) {
			defer scrapeWG.Done()
			res := globalLaneMetricsCache.getOrScrape(ctx, sp.BoardKind, sp.MetricsURL)
			scrapedByIndex[idx] = &res
		}(i, specs[i])
	}

	// lane index by canonical id and by alias.
	byID := make(map[string]*laneSpec, len(specs))
	aliasToID := make(map[string]string)
	for i := range specs {
		byID[strings.ToLower(specs[i].Name)] = &specs[i]
		for _, a := range specs[i].Aliases {
			aliasToID[strings.ToLower(a)] = specs[i].Name
		}
	}
	// legacy aliases map onto canonical lane ids when counting usage.
	for alias, canonical := range map[string]string{
		"dense1": "cyber2",
		"fast":   "cyber2",
		"dense2": "swarm2",
		"worker": "swarm2",
		"flash1": "cyber1",
	} {
		if _, ok := byID[strings.ToLower(canonical)]; ok {
			aliasToID[alias] = canonical
		}
	}

	occupantsByLane := make(map[string][]laneOccupant)
	for _, ls := range live {
		th, ok := s.store.GetThread(ls.threadID)
		if !ok || th.ArchivedAt != nil {
			continue
		}
		model := ls.sessionID
		var sess *storepkg.Session
		if sid, live2 := s.runningSession(ls.threadID); live2 {
			if st, ok := s.store.GetSession(sid); ok {
				sess = &st
			}
		}
		if sess == nil {
			continue
		}
		model = strings.TrimSpace(sess.Model)
		if model == "" && th.ModelOverride != nil {
			model = strings.TrimSpace(*th.ModelOverride)
		}
		laneID, kind, tomteID, tomteName := s.laneForThread(th, model, byID, aliasToID)
		if laneID == "" {
			// A model that matches no configured local lane (a cloud model):
			// skipped, so totals stay a clean local-fleet picture.
			continue
		}
		occ := laneOccupant{
			ThreadID:  th.ID,
			Title:     th.Title,
			Kind:      kind,
			TomteID:   tomteID,
			TomteName: tomteName,
			SessionID: ls.sessionID,
			Model:     model,
		}
		occupantsByLane[laneID] = append(occupantsByLane[laneID], occ)
	}

	scrapeWG.Wait()

	out := lanesCapacityResponse{Lanes: []laneCapacityView{}}
	var fleetTokS float64
	for i := range specs {
		spec := &specs[i]
		occ := occupantsByLane[spec.Name]
		if occ == nil {
			occ = []laneOccupant{}
		} else {
			sort.Slice(occ, func(a, b int) bool {
				return occ[a].ThreadID < occ[b].ThreadID
			})
		}
		tel := buildLaneTelemetry(*spec, occ, scrapedByIndex[i])
		if tel.Reachable && tel.TokS > 0 {
			fleetTokS += tel.TokS
		}
		view := laneCapacityView{
			ID:            spec.Name,
			Host:          spec.Host,
			Card:          spec.Card,
			MaxSlots:      spec.MaxSlots,
			UsedSlots:     len(occ),
			FreeSlots:     spec.MaxSlots - len(occ),
			Overbooked:    len(occ) > spec.MaxSlots,
			State:         spec.State,
			WindowPerSlot: spec.WindowPerSlot,
			Occupants:     occ,
			Telemetry:     tel,
		}
		if view.FreeSlots < 0 {
			view.FreeSlots = 0
		}
		out.TotalUsed += view.UsedSlots
		out.TotalMax += view.MaxSlots
		out.Lanes = append(out.Lanes, view)
	}
	out.FleetTokS = round2(fleetTokS)
	out.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return out
}

// laneForThread resolves a running thread to a configured lane (by its model
// or the Tomte's model) and classifies it: tomte | project | scratch. Returns
// an empty laneID when the model matches no configured lane.
func (s *Server) laneForThread(th storepkg.Thread, model string, byID map[string]*laneSpec, aliasToID map[string]string) (laneID, kind, tomteID, tomteName string) {
	kind = "project"
	switch th.Kind {
	case storepkg.ThreadKindTomte:
		kind = "tomte"
	case storepkg.ThreadKindChat:
		kind = "scratch"
	}
	if th.Kind == storepkg.ThreadKindTomte {
		if tm, ok := s.store.GetTomteByThreadID(th.ID); ok {
			tomteID, tomteName = tm.ID, tm.Name
		}
	}
	if th.ProjectID == storepkg.ChatScratchProjectID && kind != "tomte" {
		kind = "scratch"
	}
	candidates := []string{}
	if m := strings.TrimSpace(model); m != "" {
		candidates = append(candidates, m)
	}
	if th.ModelOverride != nil && strings.TrimSpace(*th.ModelOverride) != "" {
		candidates = append(candidates, strings.TrimSpace(*th.ModelOverride))
	}
	if th.Kind == storepkg.ThreadKindTomte {
		if tm, ok := s.store.GetTomteByThreadID(th.ID); ok && strings.TrimSpace(tm.Model) != "" {
			candidates = append(candidates, strings.TrimSpace(tm.Model))
		}
	}
	for _, cand := range candidates {
		lower := strings.ToLower(cand)
		if id, ok := byID[lower]; ok {
			return id.Name, kind, tomteID, tomteName
		}
		if id, ok := aliasToID[lower]; ok {
			return id, kind, tomteID, tomteName
		}
		// The model may carry an endpoint/lane prefix (e.g. "host-a/swarm1").
		if idx := strings.LastIndex(cand, "/"); idx >= 0 {
			tail := strings.ToLower(strings.TrimSpace(cand[idx+1:]))
			if id, ok := byID[tail]; ok {
				return id.Name, kind, tomteID, tomteName
			}
			if id, ok := aliasToID[tail]; ok {
				return id, kind, tomteID, tomteName
			}
		}
	}
	return "", kind, tomteID, tomteName
}
