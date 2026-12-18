package agent

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNotifyGatewayReusesClientAndCapsConcurrency(t *testing.T) {
	orig := gatewayHTTPClient
	t.Cleanup(func() { gatewayHTTPClient = orig })

	release := make(chan struct{})
	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	var started sync.WaitGroup
	started.Add(maxGatewayInFlight)

	var total atomic.Int32
	gatewayHTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxSeen.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			if total.Add(1) <= int32(maxGatewayInFlight) {
				started.Done()
			}
			<-release
			inFlight.Add(-1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	// Fill all concurrency slots, then fire burst beyond the cap.
	for i := 0; i < maxGatewayInFlight; i++ {
		NotifyGateway("http://gateway.invalid", "evt", "agent", nil)
	}
	started.Wait()
	for i := 0; i < 8; i++ {
		NotifyGateway("http://gateway.invalid", "burst", "agent", nil)
	}
	close(release)

	// Drain all slots to ensure goroutines exit cleanly under -race.
	for i := 0; i < maxGatewayInFlight; i++ {
		gatewaySem <- struct{}{}
	}
	for i := 0; i < maxGatewayInFlight; i++ {
		<-gatewaySem
	}

	if got := maxSeen.Load(); got > int32(maxGatewayInFlight) {
		t.Fatalf("in-flight concurrency exceeded cap: got %d, want <= %d", got, maxGatewayInFlight)
	}
	if got := total.Load(); got != int32(maxGatewayInFlight) {
		t.Fatalf("expected burst calls beyond cap to be dropped: got %d calls, want %d", got, maxGatewayInFlight)
	}
}
