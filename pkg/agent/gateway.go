package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// AgentCommTimeout bounds the HTTP clients used for gateway and peer calls.
const AgentCommTimeout = 120 * time.Second

// maxGatewayInFlight caps concurrent background gateway notification calls so
// event bursts cannot spawn unbounded goroutines or connection pools.
const maxGatewayInFlight = 4

var (
	gatewayHTTPClient = &http.Client{Timeout: AgentCommTimeout}
	gatewaySem        = make(chan struct{}, maxGatewayInFlight)
)

func NotifyGateway(gatewayURL, eventType, agentName string, metadata map[string]interface{}) {
	if gatewayURL == "" {
		return
	}
	select {
	case gatewaySem <- struct{}{}:
	default:
		LogJSON("warn", "gateway notify dropped: concurrency cap reached", map[string]interface{}{
			"event_type": eventType,
			"agent":      agentName,
		})
		return
	}
	go func() {
		defer func() { <-gatewaySem }()
		payload := map[string]interface{}{
			"type":     eventType,
			"agent":    agentName,
			"metadata": metadata,
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequest(http.MethodPost, strings.TrimRight(gatewayURL, "/")+"/api/v1/events", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := gatewayHTTPClient.Do(req)
		if err != nil {
			LogJSON("warn", "gateway notify failed", map[string]interface{}{"error": err.Error()})
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
}
