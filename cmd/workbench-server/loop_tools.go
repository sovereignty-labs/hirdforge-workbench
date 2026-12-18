// Agent bounded-loop tools:
//
//   - start_loop  (depth-0 only)
//   - cancel_loop (depth-0 only)
//   - list_loops  (depth-0 and child, read-only)
//   - get_loop    (depth-0 and child, read-only)
package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	startLoopToolName  = "start_loop"
	listLoopsToolName  = "list_loops"
	getLoopToolName    = "get_loop"
	cancelLoopToolName = "cancel_loop"
)

func argIntVal(args map[string]interface{}, keys ...string) (int, bool, error) {
	for _, k := range keys {
		v, ok := args[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if n != float64(int(n)) {
				return 0, true, fmt.Errorf("%s must be an integer", k)
			}
			return int(n), true, nil
		case int:
			return n, true, nil
		case int64:
			return int(n), true, nil
		default:
			return 0, true, fmt.Errorf("%s must be an integer", k)
		}
	}
	return 0, false, nil
}

// resolveLoopTargetThread returns the thread ID to operate on. When threadId is
// omitted it defaults to the calling thread. When explicitly provided, it must
// exist and belong to the same project as the calling thread so an agent cannot
// silently start or cancel loops across unrelated projects.
func (s *Server) resolveLoopTargetThread(callingThreadID, requestedThreadID string) (string, error) {
	if requestedThreadID == "" || requestedThreadID == callingThreadID {
		return callingThreadID, nil
	}
	caller, ok := s.store.GetThread(callingThreadID)
	if !ok {
		return "", fmt.Errorf("calling thread %s not found", callingThreadID)
	}
	target, ok := s.store.GetThread(requestedThreadID)
	if !ok {
		return "", fmt.Errorf("thread %s not found", requestedThreadID)
	}
	if target.ProjectID != caller.ProjectID {
		return "", fmt.Errorf("thread %s belongs to a different project", requestedThreadID)
	}
	return target.ID, nil
}

// --- start_loop -------------------------------------------------------------

type startLoopTool struct {
	server   *Server
	threadID string
}

func (t *startLoopTool) Name() string { return startLoopToolName }

func (t *startLoopTool) Description() string {
	return "Start a bounded loop on this thread (or another thread in the same project). Supported kinds: 'verify-until-green' (requires verifyCommand), 'implement-review-fix' (optional reviewPrompt, reviewHarness, reviewModel), or 'queue-drain'. The loop runs in the background, waits for any in-flight turn to finish before starting its next turn, and appears live under the header Loops button. Optional arguments: threadId (string), goal (string), verifyCommand (string), reviewPrompt (string), reviewHarness (string), reviewModel (string), maxIterations (integer), maxWallClockSec (integer), stopOnError (bool, default true)."
}

func (t *startLoopTool) Parameters() map[string]string {
	return map[string]string{
		"kind":          "Loop kind: 'verify-until-green' | 'implement-review-fix' | 'queue-drain'",
		"goal":          "Optional goal / objective description for the bounded loop",
		"verifyCommand": "Shell verification command (required for 'verify-until-green')",
		"maxIterations": "Optional maximum number of iterations (integer)",
	}
}

func (t *startLoopTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	kind := argStrAny(args, "kind")
	if kind == "" {
		return toolpkg.ToolResult{Error: "kind is required ('verify-until-green', 'implement-review-fix', or 'queue-drain')"}
	}
	targetID, err := t.server.resolveLoopTargetThread(t.threadID, argStrAny(args, "threadId", "thread_id"))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	payload := map[string]any{
		"kind": kind,
	}
	if goal := argStrAny(args, "goal"); goal != "" {
		payload["goal"] = goal
	}
	if verifyCmd := argStrAny(args, "verifyCommand", "verify_command"); verifyCmd != "" {
		payload["verify_command"] = verifyCmd
	}
	if reviewPrompt := argStrAny(args, "reviewPrompt", "review_prompt"); reviewPrompt != "" {
		payload["review_prompt"] = reviewPrompt
	}
	if reviewHarness := argStrAny(args, "reviewHarness", "review_harness"); reviewHarness != "" {
		payload["review_harness"] = reviewHarness
	}
	if reviewModel := argStrAny(args, "reviewModel", "review_model"); reviewModel != "" {
		payload["review_model"] = reviewModel
	}
	if maxIter, ok, err := argIntVal(args, "maxIterations", "max_iterations"); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	} else if ok {
		payload["max_iterations"] = maxIter
	}
	if maxWall, ok, err := argIntVal(args, "maxWallClockSec", "max_wall_clock_sec"); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	} else if ok {
		payload["max_wall_clock_sec"] = maxWall
	}
	if stopOnErr := argBoolPtr(args, "stopOnError", "stop_on_error"); stopOnErr != nil {
		payload["stop_on_error"] = *stopOnErr
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	row, err := t.server.startLoopFromJSON(targetID, raw)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"loop": row,
	})
}

// --- list_loops -------------------------------------------------------------

type listLoopsTool struct {
	server   *Server
	threadID string
}

func (t *listLoopsTool) Name() string { return listLoopsToolName }

func (t *listLoopsTool) Description() string {
	return "List bounded loops for this thread (or another thread in the same project), including the activeLoopId if one is running. Optional arguments: threadId (string), includeIterations (bool)."
}

func (t *listLoopsTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *listLoopsTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	targetID, err := t.server.resolveLoopTargetThread(t.threadID, argStrAny(args, "threadId", "thread_id"))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	runs, err := t.server.store.ListLoopRuns(targetID, 0)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	activeID := ""
	if t.server.loopsEngine != nil {
		if st, ok := t.server.loopsEngine.ActiveForThread(targetID); ok {
			activeID = st.Spec.ID
		}
	}
	incPtr := argBoolPtr(args, "includeIterations", "include_iterations")
	include := incPtr != nil && *incPtr
	out := make([]loopRunWithIterations, 0, len(runs))
	for _, run := range runs {
		item := loopRunWithIterations{LoopRun: run}
		if include || run.ID == activeID {
			its, err := t.server.store.ListLoopIterations(run.ID)
			if err != nil {
				return toolpkg.ToolResult{Error: err.Error()}
			}
			item.Iterations = its
		}
		out = append(out, item)
	}
	return jsonToolOutput(map[string]any{
		"threadId":     targetID,
		"activeLoopId": activeID,
		"loops":        out,
	})
}

// --- get_loop ---------------------------------------------------------------

type getLoopTool struct {
	server   *Server
	threadID string
}

func (t *getLoopTool) Name() string { return getLoopToolName }

func (t *getLoopTool) Description() string {
	return "Inspect a bounded loop run and its recorded iterations by loopId."
}

func (t *getLoopTool) Parameters() map[string]string {
	return map[string]string{
		"loopId": "Bounded loop run id returned by start_loop or list_loops",
	}
}

func (t *getLoopTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	loopID := argStrAny(args, "loopId", "loop_id")
	if loopID == "" {
		return toolpkg.ToolResult{Error: "loopId is required"}
	}
	run, err := t.server.store.GetLoopRun(loopID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if _, err := t.server.resolveLoopTargetThread(t.threadID, run.ThreadID); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	its, err := t.server.store.ListLoopIterations(loopID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"loop":       run,
		"iterations": its,
	})
}

// --- cancel_loop ------------------------------------------------------------

type cancelLoopTool struct {
	server   *Server
	threadID string
}

func (t *cancelLoopTool) Name() string { return cancelLoopToolName }

func (t *cancelLoopTool) Description() string {
	return "Cancel an active bounded loop. Optional arguments: loopId (string; when omitted, cancels the active loop on this thread)."
}

func (t *cancelLoopTool) Parameters() map[string]string {
	return map[string]string{
		"loopId": "Optional bounded loop run id (defaults to active loop on current thread)",
	}
}

func (t *cancelLoopTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	loopID := argStrAny(args, "loopId", "loop_id")
	if loopID == "" {
		targetID, err := t.server.resolveLoopTargetThread(t.threadID, argStrAny(args, "threadId", "thread_id"))
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		if t.server.loopsEngine == nil {
			return toolpkg.ToolResult{Error: "loop engine is not initialised"}
		}
		st, ok := t.server.loopsEngine.ActiveForThread(targetID)
		if !ok {
			return toolpkg.ToolResult{Error: loops.ErrNotActive.Error()}
		}
		loopID = st.Spec.ID
	} else {
		run, err := t.server.store.GetLoopRun(loopID)
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		if _, err := t.server.resolveLoopTargetThread(t.threadID, run.ThreadID); err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
	}
	cur, err := t.server.cancelLoopRun(context.Background(), loopID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"loop": cur,
	})
}
