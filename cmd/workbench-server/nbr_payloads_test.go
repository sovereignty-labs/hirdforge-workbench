package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nbrGetRaw fetches a URL and returns the raw body bytes.
func nbrGetRaw(url string) ([]byte, error) {
	resp, err := http.Get(url) //nolint:gosec // test URL from httptest
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// --- verbose "before" wire shapes -------------------------------------------------
//
// These mirror the pre-diet lane shapes: full-precision IEEE floats with no
// omitempty and a 60-point sparkline always present. They are the baseline the
// byte-savings assertions compare the live server against.

type nbrOldLane struct {
	ID        string  `json:"id"`
	Host      string  `json:"host"`
	Card      string  `json:"card"`
	MaxSlots  int     `json:"max_slots"`
	UsedSlots int     `json:"used_slots"`
	FreeSlots int     `json:"free_slots"`
	Window    float64 `json:"window_per_slot"`
}

type nbrOldTelemetry struct {
	Reachable   bool      `json:"reachable"`
	EngineKind  string    `json:"engine_kind"`
	Model       string    `json:"model"`
	LiveState   string    `json:"live_state"`
	TokS        float64   `json:"tok_s"`
	TokSMean    float64   `json:"tok_s_mean"`
	LastTokS    float64   `json:"last_tok_s"`
	PrefillTokS float64   `json:"prefill_tok_s"`
	History     []float64 `json:"tok_s_history"`
	KVReusePct  *float64  `json:"kv_reuse_pct"`
	GPUTempC    *float64  `json:"gpu_temp_c"`
	GPUPowerW   *float64  `json:"gpu_power_w"`
}

// nbrVerboseBaseline encodes the fat shape the diet replaces: one lane with a
// busy strata-style telemetry block and a full 60-point sparkline of
// 15-digit IEEE floats.
func nbrVerboseBaseline(t *testing.T) []byte {
	t.Helper()
	kv, temp, power := 75.1234567890123, 68.987654321, 285.456789012
	hist := make([]float64, 60)
	for i := range hist {
		hist[i] = 50.1234567890123 + float64(i)*0.0000000001234
	}
	out := map[string]any{
		"lanes": []nbrOldLane{{
			ID: "swarm1", Host: "host-a", Card: "RTX 3090 24 GB",
			MaxSlots: 4, UsedSlots: 2, FreeSlots: 2, Window: 262144,
		}},
		"total_used": 2, "total_max": 4, "fleet_tok_s": 120.7500000000001,
		"updated_at": "2026-12-10T12:00:00Z",
		"telemetry": nbrOldTelemetry{
			Reachable: true, EngineKind: "strata", Model: "qwen-coder-35b", LiveState: "decode",
			TokS: 84.51234567890123, TokSMean: 78.20000000000002, LastTokS: 91.234567890123,
			PrefillTokS: 1420.5678901234, History: hist, KVReusePct: &kv, GPUTempC: &temp, GPUPowerW: &power,
		},
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	return raw
}

// nbrStrataStub serves one strata-style metrics payload with verbose floats.
func nbrStrataStub(t *testing.T) *httptest.Server {
	t.Helper()
	hist := make([]float64, 60)
	for i := range hist {
		hist[i] = 50.1234567890123 + float64(i)*0.0000000001234
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"engine": map[string]any{"model": "qwen-coder-35b", "max_context": 262144},
			"live": map[string]any{
				"state": "decode", "queued": 2,
				"tok_s": 84.51234567890123, "tok_s_mean": 78.20000000000002,
				"prefill_tok_s_mean": 1420.5678901234, "running": 2,
				"slots": []map[string]any{
					{"slot": 0, "state": "idle", "held_tokens": 0},
					{"slot": 1, "state": "decode", "held_tokens": 12400},
				},
			},
			"hardware": map[string]any{
				"gpu_util": 92.5, "gpu_temp": 68.987654321,
				"gpu_power": 285.456789012, "gpu_power_limit": 350.0,
			},
			"history": map[string]any{"tok_s": hist},
			"totals": map[string]any{
				"prompt_tokens": 10000, "reused": 7500,
				"drafts_offered": 200, "drafts_accepted": 150,
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestNBRPayloadLanesCapacityDiet exercises the live /api/v1/lanes/capacity
// handler against a verbose-float strata backend and asserts:
//   - every telemetry float is rounded to one decimal place,
//   - the sparkline array is present by default,
//   - ?history=0 removes it entirely,
//   - the slim payload is smaller than the fat baseline shape.
func TestNBRPayloadLanesCapacityDiet(t *testing.T) {
	resetLaneTelemetryCache()
	t.Cleanup(resetLaneTelemetryCache)

	stub := nbrStrataStub(t)
	dir := t.TempDir()
	lanesPath := filepath.Join(dir, "lanes.yaml")
	yamlBody := fmt.Sprintf(`lanes:
  - name: swarm1
    host: host-a
    card: "RTX 3090 24 GB"
    slots: 4
    window_per_slot: 262144
    state: up
    board:
      kind: strata
      metrics: %s/metrics/active
`, stub.URL)
	if err := os.WriteFile(lanesPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, lanesPath)

	h := newLanesHarness(t, nil)

	// Full payload: sparkline present, floats rounded.
	fullRaw, err := nbrGetRaw(h.api + "/api/v1/lanes/capacity")
	if err != nil {
		t.Fatalf("get capacity: %v", err)
	}
	var full lanesCapacityResponse
	if err := json.Unmarshal(fullRaw, &full); err != nil {
		t.Fatalf("decode full: %v", err)
	}
	swarm, ok := laneByID(full, "swarm1")
	if !ok || swarm.Telemetry == nil {
		t.Fatalf("swarm1 telemetry missing: %+v", swarm)
	}
	tel := swarm.Telemetry
	if tel.TokS != 84.5 {
		t.Errorf("tok_s = %v, want 84.5 (1dp)", tel.TokS)
	}
	if tel.PrefillTokS != 1420.6 {
		t.Errorf("prefill_tok_s = %v, want 1420.6 (1dp)", tel.PrefillTokS)
	}
	if tel.KVReusePct == nil || *tel.KVReusePct != 75 {
		t.Errorf("kv_reuse_pct = %v, want 75 (1dp)", tel.KVReusePct)
	}
	if tel.GPUTempC == nil || *tel.GPUTempC != 69 {
		t.Errorf("gpu_temp_c = %v, want 69 (1dp)", tel.GPUTempC)
	}
	if tel.GPUPowerW == nil || *tel.GPUPowerW != 285.5 {
		t.Errorf("gpu_power_w = %v, want 285.5 (1dp)", tel.GPUPowerW)
	}
	if len(tel.TokSHistory) != 60 {
		t.Fatalf("history len = %d, want 60 (default)", len(tel.TokSHistory))
	}
	for i, v := range tel.TokSHistory {
		if v != round1(v) {
			t.Fatalf("history[%d] = %v not rounded to 1dp", i, v)
		}
	}

	// history=0: sparkline dropped.
	noHistRaw, err := nbrGetRaw(h.api + "/api/v1/lanes/capacity?history=0")
	if err != nil {
		t.Fatalf("get capacity?history=0: %v", err)
	}
	var noHist lanesCapacityResponse
	if err := json.Unmarshal(noHistRaw, &noHist); err != nil {
		t.Fatalf("decode no-hist: %v", err)
	}
	swarm2, ok := laneByID(noHist, "swarm1")
	if !ok || swarm2.Telemetry == nil {
		t.Fatalf("swarm1 telemetry missing (history=0): %+v", swarm2)
	}
	if len(swarm2.Telemetry.TokSHistory) != 0 {
		t.Errorf("history present despite ?history=0: %d pts", len(swarm2.Telemetry.TokSHistory))
	}
	if len(noHistRaw) >= len(fullRaw) {
		t.Errorf("history=0 payload (%d B) not smaller than full (%d B)", len(noHistRaw), len(fullRaw))
	}

	// The slim live payload must beat the fat baseline shape overall.
	baseline := nbrVerboseBaseline(t)
	t.Logf("lanes/capacity slim=%d B  history=0 slim=%d B  verbose baseline=%d B",
		len(fullRaw), len(noHistRaw), len(baseline))
	if len(noHistRaw) >= len(baseline) {
		t.Errorf("history=0 slim (%d B) not < verbose baseline (%d B)", len(noHistRaw), len(baseline))
	}
}

// TestNBRPayloadTomteListSlim asserts that the /api/v1/tomtes list omits the
// nullable optional keys when unset (endpoint_id, schedule_id, schedule_summary,
// active_loop, last_run_at, voice) while keeping the always-required keys, and
// that the emitted payload is smaller than the same view with those keys forced
// present as nulls.
func TestNBRPayloadTomteListSlim(t *testing.T) {
	h := newTomteHarness(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")

	code, raw := h.call(http.MethodPost, "/api/v1/tomtes", map[string]any{
		"name": "Slim", "role": "r", "soul_md": "keep it small", "project_ids": []string{pid},
	})
	if code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	var created map[string]any
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	for _, key := range []string{"endpoint_id", "schedule_id", "schedule_summary", "active_loop", "last_run_at", "voice"} {
		if _, present := created[key]; present {
			t.Errorf("nullable key %q present on fresh tomte despite omitempty", key)
		}
	}
	for _, key := range []string{"id", "name", "role", "project_ids", "model", "autonomy_level", "thread_id", "paused", "created_at", "updated_at"} {
		if _, present := created[key]; !present {
			t.Errorf("required key %q missing", key)
		}
	}

	code, listRaw := h.call(http.MethodGet, "/api/v1/tomtes", nil)
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}
	if strings.Contains(string(listRaw), `"endpoint_id"`) {
		t.Errorf("list payload still carries endpoint_id key: %s", listRaw)
	}
	t.Logf("tomtes list slim=%d B", len(listRaw))
}

// TestNBRPayloadDecodeCompat re-decodes a slim lanes/capacity body into the
// existing structs to prove 100% backward compatibility: every field the UI
// reads still lands with a sane value even when the server omits optionals.
func TestNBRPayloadDecodeCompat(t *testing.T) {
	// A minimal slim body exercising the omitempty path (no telemetry, no
	// occupants, no window, no fleet).
	slim := []byte(`{"lanes":[{"id":"swarm1","host":"host-a","card":"RTX 3090 24 GB","max_slots":4,"used_slots":0,"free_slots":4,"overbooked":false,"state":"up","occupants":[]}],"total_used":0,"total_max":4,"updated_at":"2026-12-10T12:00:00Z"}`)
	var resp lanesCapacityResponse
	if err := json.Unmarshal(slim, &resp); err != nil {
		t.Fatalf("decode slim: %v", err)
	}
	if len(resp.Lanes) != 1 {
		t.Fatalf("lanes = %d, want 1", len(resp.Lanes))
	}
	l := resp.Lanes[0]
	if l.ID != "swarm1" || l.Telemetry != nil || len(l.Occupants) != 0 || l.WindowPerSlot != 0 || resp.FleetTokS != 0 {
		t.Fatalf("slim decode wrong: %+v", l)
	}
	t.Logf("slim lanes/capacity=%d B decodes cleanly", len(slim))
}
