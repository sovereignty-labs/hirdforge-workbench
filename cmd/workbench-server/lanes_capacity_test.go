package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// lanesHarness is a server with only the lane-capacity routes wired.
type lanesHarness struct {
	*testServer
	api string
}

func newLanesHarness(t *testing.T, mutate func(*Config)) *lanesHarness {
	t.Helper()
	h := newTestServerWith(t, mutate)
	mux := http.NewServeMux()
	h.srv.registerLaneCapacityRoutes(mux)
	api := httptest.NewServer(mux)
	t.Cleanup(api.Close)
	return &lanesHarness{testServer: h, api: api.URL}
}

func (h *lanesHarness) getCapacity(t *testing.T) (int, lanesCapacityResponse) {
	t.Helper()
	client := &http.Client{}
	resp, err := client.Get(h.api + "/api/v1/lanes/capacity")
	if err != nil {
		t.Fatalf("get capacity: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out lanesCapacityResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode capacity: %v (body=%s)", err, raw)
		}
	}
	return resp.StatusCode, out
}

func laneByID(resp lanesCapacityResponse, id string) (laneCapacityView, bool) {
	for _, l := range resp.Lanes {
		if l.ID == id {
			return l, true
		}
	}
	return laneCapacityView{}, false
}

// --- built-in defaults ---------------------------------------------------------

func TestLaneCapacityDefaults(t *testing.T) {
	t.Setenv(envLanesFile, "")
	h := newLanesHarness(t, nil)
	code, resp := h.getCapacity(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if resp.TotalMax != 12 {
		t.Fatalf("total_max = %d, want 12 (4+4+2+1+1)", resp.TotalMax)
	}
	if resp.TotalUsed != 0 || len(resp.Lanes) != 5 {
		t.Fatalf("idle fleet wrong: used=%d lanes=%d", resp.TotalUsed, len(resp.Lanes))
	}
	swarm1, ok := laneByID(resp, "swarm1")
	if !ok || swarm1.Host != "host-a" || swarm1.Card != "RTX 3090 24 GB" ||
		swarm1.MaxSlots != 4 || swarm1.WindowPerSlot != 262144 || swarm1.State != "up" ||
		swarm1.UsedSlots != 0 || swarm1.FreeSlots != 4 || swarm1.Overbooked {
		t.Fatalf("swarm1 = %+v", swarm1)
	}
	// cyber2 is the 1x512K flagship topology (1 slot, 524288 window per slot).
	cyber2, ok := laneByID(resp, "cyber2")
	if !ok || cyber2.Host != "host-c" ||
		cyber2.MaxSlots != 1 || cyber2.WindowPerSlot != 524288 || cyber2.State != "up" {
		t.Fatalf("cyber2 fallback = %+v", cyber2)
	}
	if resp.UpdatedAt == "" {
		t.Fatal("updated_at empty")
	}
}

// --- custom lanes file (YAML + JSON) -------------------------------------------

func TestLaneCapacityCustomFile(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "lanes.yaml")
	content := `# KWS fleet lanes
lanes:
  - name: alpha
    host: host-a
    card: "Test Card 8 GB"
    slots: 2
    window_per_slot: 65536
    state: up
    aliases:
      - name: a1
      - name: heavy
  - name: beta
    host: host-b
    card: Test Card 4 GB
    slots: 1
    window_per_slot: 32768
    state: down
`
	if err := os.WriteFile(yamlPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, yamlPath)
	h := newLanesHarness(t, nil)
	code, resp := h.getCapacity(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(resp.Lanes) != 2 || resp.TotalMax != 3 {
		t.Fatalf("lanes = %d, total_max = %d, want 2 lanes / 3 slots", len(resp.Lanes), resp.TotalMax)
	}
	alpha, ok := laneByID(resp, "alpha")
	if !ok || alpha.Host != "host-a" || alpha.Card != "Test Card 8 GB" || alpha.MaxSlots != 2 ||
		alpha.WindowPerSlot != 65536 || alpha.FreeSlots != 2 {
		t.Fatalf("alpha = %+v", alpha)
	}
	beta, _ := laneByID(resp, "beta")
	if beta.State != "down" {
		t.Fatalf("beta state = %q, want down", beta.State)
	}

	// JSON file, same shape.
	jsonPath := filepath.Join(dir, "lanes.json")
	jsonContent := `{"lanes":[{"name":"gamma","host":"host-c","card":"C","slots":3,"window_per_slot":1024,"state":"up","aliases":[{"name":"g"}]}]}`
	if err := os.WriteFile(jsonPath, []byte(jsonContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, jsonPath)
	h2 := newLanesHarness(t, nil)
	code, resp = h2.getCapacity(t)
	if code != http.StatusOK || len(resp.Lanes) != 1 || resp.Lanes[0].ID != "gamma" || resp.TotalMax != 3 {
		t.Fatalf("json lanes: status=%d resp=%+v", code, resp)
	}

	// A configured-but-broken file is a loud 500, never silent defaults.
	badPath := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(badPath, []byte("lanes:\n  - name: x\n    slots: zero\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, badPath)
	h3 := newLanesHarness(t, nil)
	if code, _ := h3.getCapacity(t); code != http.StatusInternalServerError {
		t.Fatalf("broken file status = %d, want 500", code)
	}
}

// --- occupancy, aliases, overbooked ---------------------------------------------

func TestLaneCapacityOccupancyAndAliases(t *testing.T) {
	t.Setenv(envLanesFile, "")
	h := newLanesHarness(t, nil)
	srv := h.srv

	proj := h.openProject(t.TempDir(), map[string]any{"git_init_declined": true})
	projectID, _ := proj["id"].(string)

	// A thread running "swarm1" occupies swarm1.
	th1, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "swarm worker", Branch: "b1", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A thread running the legacy alias "dense1" occupies cyber2.
	th2, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "dense worker", Branch: "b2", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// A thread on a cloud model is skipped (not a configured lane).
	th3, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "cloud worker", Branch: "b3", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	setRunning := func(tid, model string) string {
		t.Helper()
		ses, err := srv.store.CreateSession(storepkg.Session{
			ThreadID: tid, Status: "running", Task: "capacity test",
			Model: model, Mode: modeUnmanaged,
		})
		if err != nil {
			t.Fatal(err)
		}
		srv.hostMu.Lock()
		srv.runningByThread[tid] = ses.ID
		srv.hostMu.Unlock()
		t.Cleanup(func() {
			srv.hostMu.Lock()
			delete(srv.runningByThread, tid)
			srv.hostMu.Unlock()
		})
		return ses.ID
	}
	sidSwarm := setRunning(th1.ID, "swarm1")
	setRunning(th2.ID, "dense1")
	setRunning(th3.ID, "gpt-5-cloud")

	code, resp := h.getCapacity(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if resp.TotalUsed != 2 {
		t.Fatalf("total_used = %d, want 2 (cloud model skipped)", resp.TotalUsed)
	}
	swarm1, _ := laneByID(resp, "swarm1")
	if swarm1.UsedSlots != 1 || swarm1.FreeSlots != 3 || swarm1.Overbooked || len(swarm1.Occupants) != 1 {
		t.Fatalf("swarm1 = %+v", swarm1)
	}
	occ := swarm1.Occupants[0]
	if occ.ThreadID != th1.ID || occ.Title != "swarm worker" || occ.Kind != "project" ||
		occ.SessionID != sidSwarm || occ.Model != "swarm1" || occ.TomteID != "" {
		t.Fatalf("occupant = %+v", occ)
	}
	cyber2, _ := laneByID(resp, "cyber2")
	if cyber2.UsedSlots != 1 || len(cyber2.Occupants) != 1 || cyber2.Occupants[0].ThreadID != th2.ID {
		t.Fatalf("alias dense1 not mapped to cyber2: %+v", cyber2)
	}

	// Overbooked: register more occupants than slots on clem (1 slot).
	th4, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "clem a", Branch: "b4", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	setRunning(th4.ID, "clem")
	// clem has max 1; add a second via a fresh thread with model clem too.
	th5, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "clem b", Branch: "b5", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	setRunning(th5.ID, "clem")
	_, resp = h.getCapacity(t)
	clem, _ := laneByID(resp, "clem")
	if !clem.Overbooked || clem.UsedSlots != 2 || clem.FreeSlots != 0 {
		t.Fatalf("clem overbook wrong: %+v", clem)
	}
	if resp.TotalUsed != 4 {
		t.Fatalf("total_used = %d, want 4", resp.TotalUsed)
	}
}

// --- synthesized sublanes without live metrics ----------------------------------

func TestLaneCapacitySynthesizedSublanesWithoutMetrics(t *testing.T) {
	t.Setenv(envLanesFile, "")
	h := newLanesHarness(t, nil)
	srv := h.srv

	proj := h.openProject(t.TempDir(), map[string]any{"git_init_declined": true})
	projectID, _ := proj["id"].(string)
	th, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "synth worker", Branch: "bs1", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ses, err := srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID, Status: "running", Task: "synth test",
		Model: "swarm1", Mode: modeUnmanaged,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.hostMu.Lock()
	srv.runningByThread[th.ID] = ses.ID
	srv.hostMu.Unlock()
	t.Cleanup(func() {
		srv.hostMu.Lock()
		delete(srv.runningByThread, th.ID)
		srv.hostMu.Unlock()
	})

	code, resp := h.getCapacity(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	swarm1, ok := laneByID(resp, "swarm1")
	if !ok || swarm1.Telemetry == nil {
		t.Fatalf("swarm1 telemetry missing: %+v", swarm1)
	}
	if swarm1.Telemetry.Reachable {
		t.Fatalf("reachable = true, want false when no metrics URL configured")
	}
	if len(swarm1.Telemetry.Sublanes) != 4 {
		t.Fatalf("sublanes len = %d, want 4", len(swarm1.Telemetry.Sublanes))
	}
	if swarm1.Telemetry.Sublanes[0].Slot != 0 || swarm1.Telemetry.Sublanes[0].State != "processing" ||
		swarm1.Telemetry.Sublanes[0].WindowTokens != 262144 || swarm1.Telemetry.Sublanes[0].Occupant == nil ||
		swarm1.Telemetry.Sublanes[0].Occupant.ThreadID != th.ID {
		t.Fatalf("slot 0 wrong: %+v", swarm1.Telemetry.Sublanes[0])
	}
	for i := 1; i < 4; i++ {
		sl := swarm1.Telemetry.Sublanes[i]
		if sl.Slot != i || sl.State != "idle" || sl.Occupant != nil || sl.WindowTokens != 262144 {
			t.Fatalf("slot %d wrong: %+v", i, sl)
		}
	}
}

// --- Strata + llama.cpp live telemetry scraping ---------------------------------

func TestLaneCapacityLiveTelemetryStrataAndLlamaCpp(t *testing.T) {
	resetLaneTelemetryCache()
	t.Cleanup(resetLaneTelemetryCache)

	// Build a 65-point history to verify capping at 60.
	hist := make([]float64, 65)
	for i := range hist {
		hist[i] = float64(i + 1)
	}

	strataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics/active":
			payload := map[string]any{
				"engine": map[string]any{
					"model":         "qwen-coder-35b",
					"max_context":   262144,
					"vram_free_mib": 2048,
				},
				"live": map[string]any{
					"state":              "decode",
					"queued":             2,
					"tok_s":              84.5,
					"tok_s_mean":         78.2,
					"prefill_tok_s_mean": 1420.5,
					"running":            2,
					"slots": []map[string]any{
						{"slot": 0, "state": "idle", "held_tokens": 0},
						{"slot": 1, "state": "decode", "held_tokens": 12400},
						{"slot": 2, "state": "prefill", "held_tokens": 4096},
						{"slot": 3, "state": "idle", "held_tokens": 512},
					},
				},
				"hardware": map[string]any{
					"gpu_util":        92.5,
					"gpu_mem_used":    22548578304, // 21504 MiB
					"gpu_mem_total":   25769803776, // 24576 MiB
					"gpu_temp":        68.0,
					"gpu_power":       285.4,
					"gpu_power_limit": 350.0,
				},
				"history": map[string]any{
					"tok_s": hist,
				},
				"totals": map[string]any{
					"prompt_tokens":   10000,
					"reused":          7500,
					"drafts_offered":  200,
					"drafts_accepted": 150,
				},
				"requests": []map[string]any{
					{"decode_tok_s": 91.2},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		case "/metrics/idle":
			payload := map[string]any{
				"engine": map[string]any{"model": "cyber-35b", "max_context": 131072},
				"live": map[string]any{
					"state": "idle",
					"tok_s": nil,
					"slots": []map[string]any{
						{"slot": 0, "state": "idle", "held_tokens": 0},
						{"slot": 1, "state": "idle", "held_tokens": 0},
					},
				},
				"requests": []map[string]any{
					{"decode_tok_s": 63.4},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(strataSrv.Close)

	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, `# HELP llamacpp:predicted_tokens_seconds Average token generation speed
# TYPE llamacpp:predicted_tokens_seconds gauge
llamacpp:predicted_tokens_seconds 36.25
llamacpp:prompt_tokens_seconds 610.5
llamacpp:requests_processing 1
llamacpp:requests_deferred 3
`)
		case "/slots":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":0,"is_processing":true,"n_ctx":65536,"n_prompt_tokens":2048},{"id":1,"is_processing":false,"n_ctx":65536,"n_prompt_tokens":0}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(llamaSrv.Close)

	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	t.Cleanup(downSrv.Close)

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "lanes.yaml")
	yamlBody := fmt.Sprintf(`lanes:
  - name: strata_active
    host: host-a
    card: "GPU A 24 GB"
    slots: 4
    window_per_slot: 262144
    state: up
    board:
      kind: strata # active strata lane
      health: %s/health
      metrics: %s/metrics/active
  - name: strata_idle
    host: host-b
    card: "GPU B 16 GB"
    slots: 2
    window_per_slot: 131072
    state: up
    board:
      kind: strata
      metrics: %s/metrics/idle
  - name: llama_lane
    host: host-c
    card: "GPU C 12 GB"
    slots: 2
    window_per_slot: 65536
    state: up
    board:
      kind: llamacpp
      metrics: %s/metrics
  - name: down_lane
    host: host-d
    card: "GPU D 8 GB"
    slots: 2
    window_per_slot: 32768
    state: up
    board:
      kind: strata
      metrics: %s/metrics
`, strataSrv.URL, strataSrv.URL, strataSrv.URL, llamaSrv.URL, downSrv.URL)
	if err := os.WriteFile(yamlPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, yamlPath)

	h := newLanesHarness(t, nil)
	srv := h.srv

	// Register one running thread on strata_active to verify active-slot pairing.
	proj := h.openProject(t.TempDir(), map[string]any{"git_init_declined": true})
	projectID, _ := proj["id"].(string)
	th, err := srv.store.CreateThread(storepkg.Thread{ProjectID: projectID, Title: "active coder", Branch: "bc1", BaseBranch: "main", WorktreePath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ses, err := srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID, Status: "running", Task: "code", Model: "strata_active", Mode: modeUnmanaged,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.hostMu.Lock()
	srv.runningByThread[th.ID] = ses.ID
	srv.hostMu.Unlock()
	t.Cleanup(func() {
		srv.hostMu.Lock()
		delete(srv.runningByThread, th.ID)
		srv.hostMu.Unlock()
	})

	code, resp := h.getCapacity(t)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	// fleet_tok_s = 84.5 (strata_active) + 0 (strata_idle) + 36.3 (llama_lane,
	// rounded to 1 decimal by the payload diet) = 120.8
	if math.Abs(resp.FleetTokS-120.8) > 0.01 {
		t.Fatalf("fleet_tok_s = %v, want 120.8", resp.FleetTokS)
	}

	// Verify strata_active
	sa, ok := laneByID(resp, "strata_active")
	if !ok || sa.Telemetry == nil || !sa.Telemetry.Reachable {
		t.Fatalf("strata_active telemetry missing/unreachable: %+v", sa)
	}
	tel := sa.Telemetry
	if tel.EngineKind != "strata" || tel.Model != "qwen-coder-35b" || tel.LiveState != "decode" ||
		tel.TokS != 84.5 || tel.TokSMean != 78.2 || tel.PrefillTokS != 1420.5 || tel.Queued != 2 || tel.LastTokS != 91.2 {
		t.Fatalf("strata_active core fields wrong: %+v", tel)
	}
	if len(tel.TokSHistory) != 60 || tel.TokSHistory[0] != 6 || tel.TokSHistory[59] != 65 {
		t.Fatalf("tok_s_history wrong: len=%d first=%v last=%v", len(tel.TokSHistory), tel.TokSHistory[0], tel.TokSHistory[len(tel.TokSHistory)-1])
	}
	if tel.KVReusePct == nil || *tel.KVReusePct != 75.0 {
		t.Fatalf("kv_reuse_pct = %v, want 75.0", tel.KVReusePct)
	}
	if tel.MTPAcceptPct == nil || *tel.MTPAcceptPct != 75.0 {
		t.Fatalf("mtp_accept_pct = %v, want 75.0", tel.MTPAcceptPct)
	}
	if tel.GPUUtilPct == nil || *tel.GPUUtilPct != 92.5 ||
		tel.GPUMemUsedMiB == nil || *tel.GPUMemUsedMiB != 21504 ||
		tel.GPUMemTotalMiB == nil || *tel.GPUMemTotalMiB != 24576 ||
		tel.GPUTempC == nil || *tel.GPUTempC != 68.0 ||
		tel.GPUPowerW == nil || *tel.GPUPowerW != 285.4 ||
		tel.GPUPowerLimitW == nil || *tel.GPUPowerLimitW != 350.0 {
		t.Fatalf("strata_active hardware wrong: %+v", tel)
	}
	// Slot 1 is active ("decode"), so our active occupant should pair onto slot 1 (not idle slot 0)!
	if len(tel.Sublanes) != 4 {
		t.Fatalf("sublanes len = %d, want 4", len(tel.Sublanes))
	}
	if tel.Sublanes[0].Occupant != nil || tel.Sublanes[0].State != "idle" {
		t.Fatalf("slot 0 should be idle/unoccupied: %+v", tel.Sublanes[0])
	}
	if tel.Sublanes[1].State != "decode" || tel.Sublanes[1].HeldTokens != 12400 ||
		tel.Sublanes[1].TokS != 84.5 || tel.Sublanes[1].Occupant == nil || tel.Sublanes[1].Occupant.ThreadID != th.ID {
		t.Fatalf("slot 1 should hold active decode + paired occupant: %+v", tel.Sublanes[1])
	}
	if tel.Sublanes[2].State != "prefill" || tel.Sublanes[2].HeldTokens != 4096 {
		t.Fatalf("slot 2 should be prefill: %+v", tel.Sublanes[2])
	}

	// Verify strata_idle: live.tok_s null -> TokS == 0, LastTokS == 63.4
	si, ok := laneByID(resp, "strata_idle")
	if !ok || si.Telemetry == nil || !si.Telemetry.Reachable {
		t.Fatalf("strata_idle telemetry wrong: %+v", si)
	}
	if si.Telemetry.TokS != 0 || si.Telemetry.LastTokS != 63.4 || si.Telemetry.LiveState != "idle" {
		t.Fatalf("strata_idle speed/state wrong: %+v", si.Telemetry)
	}

	// Verify llama_lane: Prometheus + sibling /slots
	ll, ok := laneByID(resp, "llama_lane")
	if !ok || ll.Telemetry == nil || !ll.Telemetry.Reachable {
		t.Fatalf("llama_lane telemetry wrong: %+v", ll)
	}
	if ll.Telemetry.EngineKind != "llamacpp" || ll.Telemetry.TokS != 36.3 ||
		ll.Telemetry.PrefillTokS != 610.5 || ll.Telemetry.Queued != 3 || ll.Telemetry.LiveState != "processing" {
		t.Fatalf("llama_lane metrics wrong: %+v", ll.Telemetry)
	}
	if len(ll.Telemetry.Sublanes) != 2 || ll.Telemetry.Sublanes[0].State != "processing" ||
		ll.Telemetry.Sublanes[0].HeldTokens != 2048 || ll.Telemetry.Sublanes[0].WindowTokens != 65536 ||
		ll.Telemetry.Sublanes[1].State != "idle" {
		t.Fatalf("llama_lane sublanes wrong: %+v", ll.Telemetry.Sublanes)
	}

	// Verify down_lane degrades cleanly without failing the endpoint
	dl, ok := laneByID(resp, "down_lane")
	if !ok || dl.Telemetry == nil || dl.Telemetry.Reachable || len(dl.Telemetry.Sublanes) != 2 {
		t.Fatalf("down_lane should gracefully degrade: %+v", dl)
	}
}

func TestLaneCapacityMetricsCacheAndCoalescing(t *testing.T) {
	resetLaneTelemetryCache()
	origTTL := laneTelemetryCacheTTL
	laneTelemetryCacheTTL = 200 * time.Millisecond
	t.Cleanup(func() {
		laneTelemetryCacheTTL = origTTL
		resetLaneTelemetryCache()
	})

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"engine":{"model":"m1"},"live":{"state":"decode","tok_s":%d,"slots":[{"slot":0,"state":"decode","held_tokens":100}]}}`, n*10)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "lanes.json")
	jsonBody := fmt.Sprintf(`{"lanes":[{"name":"cached","host":"host-a","card":"C","slots":1,"window_per_slot":8192,"state":"up","board":{"kind":"strata","metrics":"%s/metrics"}}]}`, srv.URL)
	if err := os.WriteFile(jsonPath, []byte(jsonBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envLanesFile, jsonPath)

	h := newLanesHarness(t, nil)

	// Fire 5 concurrent requests: singleflight + cache should produce exactly 1 upstream hit.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, resp := h.getCapacity(t)
			if code != http.StatusOK || len(resp.Lanes) != 1 || resp.Lanes[0].Telemetry == nil || !resp.Lanes[0].Telemetry.Reachable {
				t.Errorf("concurrent getCapacity bad response: code=%d resp=%+v", code, resp)
			}
		}()
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits during concurrent burst = %d, want 1", got)
	}

	// Immediate follow-up stays cached.
	_, resp := h.getCapacity(t)
	if got := hits.Load(); got != 1 || resp.Lanes[0].Telemetry.TokS != 10 {
		t.Fatalf("cache miss too early: hits=%d tok_s=%v", got, resp.Lanes[0].Telemetry.TokS)
	}

	// After TTL expires, next request refreshes.
	time.Sleep(230 * time.Millisecond)
	_, resp = h.getCapacity(t)
	if got := hits.Load(); got != 2 || resp.Lanes[0].Telemetry.TokS != 20 {
		t.Fatalf("cache did not expire: hits=%d tok_s=%v", got, resp.Lanes[0].Telemetry.TokS)
	}
}

// --- realistic lanes.yaml & fallback behavior ----------------------------------

func TestLaneCapacityRealisticYAML(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "lanes.yaml")
	content := `# Realistic fleet lanes.yaml with nested blocks and bullet notes
version: 2
defaults:
  timeout_seconds: 120

lanes:
  - name: swarm1
    host: host-a
    card: "RTX 3090 24 GB"
    slots: 4
    window_per_slot: 262144
    state: up
    aliases:
      - name: local-swarm1
        opencode_display: "Swarm 1 (3090)"
      - name: qwen-swarm1
        opencode_display: "Qwen Swarm 1"
    litellm:
      name: should-not-clobber-lane-name
      model: openai/qwen4-35b-a3b
      api_base: http://192.0.2.10:8001/v1
    opencode:
      provider: local-fleet
      model: local-swarm1
    board:
      kind: strata
      health: http://192.0.2.10:8001/health
      metrics: http://192.0.2.10:8001/metrics
      gpu: {instance: "host-a:9400", uuid: "GPU-0000-1111"}
    notes:
      - "Upgraded to 4x262K KV slots"
      - "Primary local swarm lane"

  - name: cyber1
    host: host-b
    card: "RTX PRO 4000 24 GB"
    slots: 4
    window_per_slot: 262144
    state: up
    aliases:
      - name: local-cyber1
        opencode_display: "Cyber 1 (PRO 4000)"
    litellm:
      model: openai/cyber-frost-35b
    opencode:
      model: local-cyber1
    board:
      kind: strata # trailing comment
      health: http://192.0.2.11:8001/health
      metrics: http://192.0.2.11:8001/metrics
      gpu:
        instance: host-b:9400
        uuid: GPU-0000-2222
    notes:
      - "Defensive & long-context lane"

  - name: swarm2
    host: host-b
    card: "RTX 5060 Ti 16 GB"
    slots: 2
    window_per_slot: 131072
    state: up
    aliases:
      - name: local-swarm2
        opencode_display: "Swarm 2 (5060 Ti)"
    litellm:
      model: openai/qwen4-35b-a3b
    opencode:
      model: local-swarm2
    board:
      kind: strata
      health: http://192.0.2.11:8002/health
      metrics: http://192.0.2.11:8002/metrics
      gpu: {instance: "host-b:9400", uuid: "GPU-0000-3333"}
    notes:
      - "Secondary focused-edit lane"

  - name: cyber2
    host: host-c
    card: "Radeon AI PRO R9700 32 GB"
    slots: 2
    window_per_slot: 262144
    state: up
    aliases:
      - name: local-cyber2
        opencode_display: "Cyber 2 (R9700)"
    litellm:
      model: openai/cyber-frost-35b
    opencode:
      model: local-cyber2
    board:
      kind: llamacpp
      health: http://192.0.2.12:8001/health
      metrics: http://192.0.2.12:8001/metrics
      gpu: {instance: "host-c:9400", uuid: "GPU-0000-4444"}
    notes:
      - "ROCm backend lane"
      - |
        Multiline operational note
        spanning two lines.

  - name: clem
    host: host-c
    card: "RTX 3060 12 GB"
    slots: 1
    window_per_slot: 128000
    state: up
    aliases: [local-clem, clem-distill]
    board:
      kind: llamacpp
      health: http://192.0.2.12:8002/health
      metrics: http://192.0.2.12:8002/metrics
    notes:
      - "Utility distillation lane"
`
	if err := os.WriteFile(yamlPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	specs, err := loadLaneSpecsFromFile(yamlPath)
	if err != nil {
		t.Fatalf("loadLaneSpecsFromFile(realistic lanes.yaml): %v", err)
	}
	if len(specs) != 5 {
		t.Fatalf("len(specs) = %d, want 5", len(specs))
	}

	want := []struct {
		name       string
		host       string
		slots      int
		window     int
		boardKind  string
		healthURL  string
		metricsURL string
		aliases    []string
	}{
		{"swarm1", "host-a", 4, 262144, "strata", "http://192.0.2.10:8001/health", "http://192.0.2.10:8001/metrics", []string{"local-swarm1", "qwen-swarm1"}},
		{"cyber1", "host-b", 4, 262144, "strata", "http://192.0.2.11:8001/health", "http://192.0.2.11:8001/metrics", []string{"local-cyber1"}},
		{"swarm2", "host-b", 2, 131072, "strata", "http://192.0.2.11:8002/health", "http://192.0.2.11:8002/metrics", []string{"local-swarm2"}},
		{"cyber2", "host-c", 2, 262144, "llamacpp", "http://192.0.2.12:8001/health", "http://192.0.2.12:8001/metrics", []string{"local-cyber2"}},
		{"clem", "host-c", 1, 128000, "llamacpp", "http://192.0.2.12:8002/health", "http://192.0.2.12:8002/metrics", []string{"local-clem", "clem-distill"}},
	}

	for i, w := range want {
		got := specs[i]
		if got.Name != w.name || got.Host != w.host || got.MaxSlots != w.slots ||
			got.WindowPerSlot != w.window || got.BoardKind != w.boardKind ||
			got.HealthURL != w.healthURL || got.MetricsURL != w.metricsURL {
			t.Errorf("lane[%d] = %+v, want %+v", i, got, w)
		}
		if len(got.Aliases) != len(w.aliases) {
			t.Errorf("lane %q aliases = %v, want %v", got.Name, got.Aliases, w.aliases)
			continue
		}
		for j := range w.aliases {
			if got.Aliases[j] != w.aliases[j] {
				t.Errorf("lane %q alias[%d] = %q, want %q", got.Name, j, got.Aliases[j], w.aliases[j])
			}
		}
	}
}

func TestLoadLaneSpecsFallbackWarningOnMalformed(t *testing.T) {
	t.Setenv(envLanesFile, "")
	dir := t.TempDir()
	badFallback := filepath.Join(dir, "bad-lanes.yaml")
	if err := os.WriteFile(badFallback, []byte("lanes:\n  - name: broken\n    slots: not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origPaths := laneFleetFallbackPaths
	laneFleetFallbackPaths = []string{badFallback}
	t.Cleanup(func() { laneFleetFallbackPaths = origPaths })

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	specs, err := loadLaneSpecs()
	if err != nil {
		t.Fatalf("malformed fallback file must fall back cleanly, got err: %v", err)
	}
	if len(specs) != len(defaultKWSLanes()) {
		t.Fatalf("fallback specs len = %d, want %d defaults", len(specs), len(defaultKWSLanes()))
	}
	if !strings.Contains(logBuf.String(), "falling back to built-in defaults") {
		t.Errorf("expected warning log on malformed fallback file, got %q", logBuf.String())
	}
}
