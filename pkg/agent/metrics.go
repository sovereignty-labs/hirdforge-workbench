package agent

import (
	"sync"
	"sync/atomic"
)

var (
	toolCalls              int64
	metricsToolCallsTotal  int64
	metricsStallsTotal     int64
	toolMetricMu           sync.Mutex
	metricsToolCallsByTool = map[string]*int64{}
)

// ToolCallsTotal returns the running count of tool calls executed by the loop.
func ToolCallsTotal() int64 { return atomic.LoadInt64(&toolCalls) }

// MetricsStallsTotal returns the running count of inference stalls detected.
func MetricsStallsTotal() int64 { return atomic.LoadInt64(&metricsStallsTotal) }

func incToolMetric(tool string) {
	toolMetricMu.Lock()
	ptr, ok := metricsToolCallsByTool[tool]
	if !ok {
		ptr = new(int64)
		metricsToolCallsByTool[tool] = ptr
	}
	toolMetricMu.Unlock()
	atomic.AddInt64(ptr, 1)
}

// SnapshotToolMetrics returns a copy of the per-tool call counters.
func SnapshotToolMetrics() map[string]int64 {
	toolMetricMu.Lock()
	defer toolMetricMu.Unlock()
	out := make(map[string]int64, len(metricsToolCallsByTool))
	for k, v := range metricsToolCallsByTool {
		out[k] = atomic.LoadInt64(v)
	}
	return out
}
