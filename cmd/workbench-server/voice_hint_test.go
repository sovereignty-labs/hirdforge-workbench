package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// Wave 2B: an active-call voice message keeps the durable transcript clean
// while the model prompt carries the brevity hint.

// voiceRecordingHarness records the spec prompt of every turn it runs.
type voiceRecordingHarness struct {
	fakeHarness
}

func TestVoiceCallPromptCarriesBrevityHint(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	fake := &fakeHarness{}
	h.srv.harnesses[harness.NativeID] = fake

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	spoken := "hey, what is the status of the deploy"
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text":       spoken,
		"voice_call": true,
	})
	if code != http.StatusAccepted {
		t.Fatalf("post voice message: %d %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	fake.mu.Lock()
	specs := fake.specs
	fake.mu.Unlock()
	if len(specs) != 1 {
		t.Fatalf("harness ran %d turns, want 1", len(specs))
	}
	// The model-facing prompt carries the brevity hint AND the exact words.
	if !strings.HasPrefix(specs[0].Prompt, voiceCallBrevityHint) {
		t.Errorf("voice turn prompt missing brevity hint prefix: %q", specs[0].Prompt)
	}
	if !strings.HasSuffix(specs[0].Prompt, spoken) {
		t.Errorf("voice turn prompt does not end with the spoken text: %q", specs[0].Prompt)
	}

	// The durable transcript stays 100% clean: no hint in the stored message.
	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d", code)
	}
	assertTexts(t, body, []string{spoken, "fake reply " + specs[0].Prompt})
	for i, m := range body["messages"].([]any) {
		mMap := m.(map[string]any)
		// Only user messages must stay clean; the assistant echo quotes the
		// full model-facing prompt (hint included) by design.
		if str(mMap, "role") != "user" {
			continue
		}
		if strings.Contains(str(mMap, "text"), voiceCallBrevityHint) {
			t.Errorf("stored message %d leaked the voice hint into SQLite", i)
		}
	}
}

func TestVoiceCallOmittedLeavesPromptUnchanged(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	fake := &fakeHarness{}
	h.srv.harnesses[harness.NativeID] = fake

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	spoken := "typed, not spoken"
	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text": spoken,
	})
	if code != http.StatusAccepted {
		t.Fatalf("post message: %d %v", code, ses)
	}
	waitTerminal(t, h, str(ses, "id"))

	fake.mu.Lock()
	specs := fake.specs
	fake.mu.Unlock()
	if len(specs) != 1 {
		t.Fatalf("harness ran %d turns, want 1", len(specs))
	}
	if specs[0].Prompt != spoken {
		t.Errorf("non-voice prompt = %q, want the raw text unchanged", specs[0].Prompt)
	}
	if strings.Contains(specs[0].Prompt, voiceCallBrevityHint) {
		t.Errorf("non-voice prompt leaked the brevity hint: %q", specs[0].Prompt)
	}
}

// A queued voice steer onto a running turn: the model-facing steer line
// carries the hint, but the transcript still stores the exact words.
func TestVoiceCallQueuedSteerCarriesHintToModel(t *testing.T) {
	repo := newCommittedRepo(t)
	stub := newStubModel(t, 0)
	h := newTestServerWith(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	fake := &blockingFakeHarness{started: make(chan struct{})}
	h.srv.harnesses[harness.NativeID] = fake

	proj := h.openProject(repo, nil)
	th := h.createThread(str(proj, "id"), nil)
	tid := str(th, "id")

	code, ses := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text": "first spoken line",
	})
	if code != http.StatusAccepted {
		t.Fatalf("post first: %d %v", code, ses)
	}
	fake.waitStarted(t)
	// The steer lands while the first turn is still running.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text":       "spoken steer",
		"mode":       "steer",
		"voice_call": true,
	})
	if code != http.StatusAccepted {
		t.Fatalf("post steer: %d", code)
	}
	waitTerminal(t, h, str(ses, "id"))

	fake.mu.Lock()
	steers := fake.steersSeen
	fake.mu.Unlock()
	if len(steers) == 0 {
		t.Fatal("no steer was injected into the running turn")
	}
	if !strings.HasPrefix(steers[0], voiceCallBrevityHint) || !strings.HasSuffix(steers[0], "spoken steer") {
		t.Errorf("voice steer line = %q, want hint + exact words", steers[0])
	}

	code, body := h.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/messages", nil)
	if code != http.StatusOK {
		t.Fatalf("messages: %d", code)
	}
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		if strings.Contains(str(m.(map[string]any), "text"), voiceCallBrevityHint) {
			t.Errorf("stored message leaked the voice hint: %v", m)
		}
	}
}

// blockingFakeHarness pauses RunTurn until released, and records every
// Steers() drain it observes (Wave 2B steer-hint test).
type blockingFakeHarness struct {
	mu         sync.Mutex
	steersSeen []string
	notified   bool
	started    chan struct{}
	releaseCh  chan struct{}
}

func (f *blockingFakeHarness) ID() string { return "fake-block" }

func (f *blockingFakeHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: "fake-block", Driver: "test"}, nil
}

func (f *blockingFakeHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	f.mu.Lock()
	if !f.notified {
		f.notified = true
		f.mu.Unlock()
		close(f.started)
	} else {
		f.mu.Unlock()
	}
	// Wait until the steer is enqueued (voiceNotify wakes us), then drain.
	for {
		lines := io.Steers()
		if len(lines) > 0 {
			f.mu.Lock()
			f.steersSeen = append(f.steersSeen, lines...)
			f.mu.Unlock()
			break
		}
		select {
		case <-io.SteerNotify():
		case <-ctx.Done():
			return harness.TurnResult{}, ctx.Err()
		case <-time.After(2 * time.Second):
			return harness.TurnResult{Final: "no steer"}, nil
		}
	}
	io.Text("ok")
	return harness.TurnResult{Final: "ok"}, nil
}

func (f *blockingFakeHarness) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("harness never started")
	}
}

var _ harness.Harness = (*blockingFakeHarness)(nil)
