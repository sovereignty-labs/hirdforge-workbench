package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestLoopToolsPolicyMatrix(t *testing.T) {
	for _, toolName := range []string{listLoopsToolName, getLoopToolName} {
		for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
			if tier, _, _ := classify(mode, toolName, nil, "/tmp"); tier != tierFree {
				t.Fatalf("%s in %s = %s, want free", toolName, mode, tier)
			}
		}
	}
	for _, toolName := range []string{startLoopToolName, cancelLoopToolName} {
		for _, mode := range []string{modeStandard, modeManaged} {
			if tier, _, _ := classify(mode, toolName, nil, "/tmp"); tier != tierHeld {
				t.Fatalf("%s in %s = %s, want held", toolName, mode, tier)
			}
		}
		if tier, _, _ := classify(modeUnmanaged, toolName, nil, "/tmp"); tier != tierFree {
			t.Fatalf("%s in unmanaged = %s, want free", toolName, tier)
		}
	}
}

func TestLoopToolsStartListGetCancel(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo1 := newCommittedRepo(t)
	repo2 := newCommittedRepo(t)
	p1 := h.openProject(repo1, nil)
	p2 := h.openProject(repo2, nil)
	th1 := h.createThread(str(p1, "id"), map[string]any{"title": "loop owner"})
	th2 := h.createThread(str(p2, "id"), map[string]any{"title": "other project"})
	tid1 := str(th1, "id")
	tid2 := str(th2, "id")

	startTool := &startLoopTool{server: h.srv, threadID: tid1}
	listTool := &listLoopsTool{server: h.srv, threadID: tid1}
	getTool := &getLoopTool{server: h.srv, threadID: tid1}
	cancelTool := &cancelLoopTool{server: h.srv, threadID: tid1}

	// Cross-project start_loop must be refused.
	crossRes := startTool.Execute(map[string]any{
		"threadId":      tid2,
		"kind":          "verify-until-green",
		"verifyCommand": "true",
	})
	if crossRes.Error == "" {
		t.Fatalf("expected cross-project start_loop to fail, got output=%s", crossRes.Output)
	}

	// Start a quick passing verify-until-green loop on the calling thread.
	startRes := startTool.Execute(map[string]any{
		"kind":          "verify-until-green",
		"goal":          "agent started verify",
		"verifyCommand": "true",
		"maxIterations": 2,
	})
	if startRes.Error != "" {
		t.Fatalf("start_loop error: %s", startRes.Error)
	}
	var started struct {
		Loop struct {
			ID       string `json:"id"`
			ThreadID string `json:"thread_id"`
			Goal     string `json:"goal"`
		} `json:"loop"`
	}
	if err := json.Unmarshal([]byte(startRes.Output), &started); err != nil {
		t.Fatalf("unmarshal start_loop output: %v (raw=%s)", err, startRes.Output)
	}
	if started.Loop.ID == "" || started.Loop.ThreadID != tid1 || started.Loop.Goal != "agent started verify" {
		t.Fatalf("unexpected start_loop payload: %+v", started)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.srv.loopsEngine.Wait(ctx, started.Loop.ID); err != nil {
		t.Fatalf("wait for verify loop: %v", err)
	}

	// list_loops returns the completed run with iterations when requested.
	listRes := listTool.Execute(map[string]any{"includeIterations": true})
	if listRes.Error != "" {
		t.Fatalf("list_loops error: %s", listRes.Error)
	}
	var listed struct {
		ThreadID     string `json:"threadId"`
		ActiveLoopID string `json:"activeLoopId"`
		Loops        []struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			Iterations []any  `json:"iterations"`
		} `json:"loops"`
	}
	if err := json.Unmarshal([]byte(listRes.Output), &listed); err != nil {
		t.Fatalf("unmarshal list_loops output: %v", err)
	}
	if listed.ThreadID != tid1 || len(listed.Loops) != 1 || listed.Loops[0].ID != started.Loop.ID || listed.Loops[0].Status != "completed" {
		t.Fatalf("unexpected list_loops payload: %+v", listed)
	}

	// get_loop returns the run and its recorded iteration.
	getRes := getTool.Execute(map[string]any{"loopId": started.Loop.ID})
	if getRes.Error != "" {
		t.Fatalf("get_loop error: %s", getRes.Error)
	}
	var got struct {
		Loop struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"loop"`
		Iterations []struct {
			Passed bool `json:"passed"`
		} `json:"iterations"`
	}
	if err := json.Unmarshal([]byte(getRes.Output), &got); err != nil {
		t.Fatalf("unmarshal get_loop output: %v", err)
	}
	if got.Loop.Status != "completed" || len(got.Iterations) != 1 || !got.Iterations[0].Passed {
		t.Fatalf("unexpected get_loop payload: %+v", got)
	}

	// Start a slow verify loop and cancel it via cancel_loop (omitting loopId -> cancels active on thread).
	slowRes := startTool.Execute(map[string]any{
		"kind":          "verify-until-green",
		"goal":          "agent slow loop",
		"verifyCommand": "sleep 10",
		"maxIterations": 2,
	})
	if slowRes.Error != "" {
		t.Fatalf("start_loop (slow) error: %s", slowRes.Error)
	}
	cancelRes := cancelTool.Execute(map[string]any{})
	if cancelRes.Error != "" {
		t.Fatalf("cancel_loop error: %s", cancelRes.Error)
	}
	var cancelled struct {
		Loop struct {
			Status string `json:"status"`
		} `json:"loop"`
	}
	if err := json.Unmarshal([]byte(cancelRes.Output), &cancelled); err != nil {
		t.Fatalf("unmarshal cancel_loop output: %v", err)
	}
	if cancelled.Loop.Status != "cancelled" {
		t.Fatalf("cancelled status = %q, want cancelled", cancelled.Loop.Status)
	}
}
