package main

import (
	"context"
	"sync"
)

// Wave 2B: the live-voice-call brevity hint.
//
// When the operator speaks to a thread through an active voice call, the
// stored user message stays the exact spoken transcript (a chat bubble must
// read what was said), but the model needs to know it is answering aloud.
// The hint rides ONLY the runtime prompt (turnEnv.prompt / the steer line
// delivered to a running turn) — never SQLite, never Session.Task.
//
// Like automationOrigin, the flag rides the start context through startTurn
// and per queued item in memory: it is liveness for in-flight turns, not
// durable state.
const voiceCallBrevityHint = "The user is speaking to you on a live voice call right now. " +
	"Keep your reply concise, conversational, and easy to follow aloud " +
	"(aim for 2-4 short spoken sentences, bottom line first, avoiding long tables, " +
	"raw file paths, or code walls unless explicitly asked for full details)."

// --- the flag on a running turn ------------------------------------------------

// hostVoiceCall marks the turn whose session host is running, so a queued
// steer with voice_call=true carries its brevity hint to the running turn's
// next model call. The host is created inside launchSession (which does not
// take a voice flag), so the flag rides a small side map keyed by session id
// instead of the sessionHost struct.
type voiceCallFlags struct {
	mu      sync.Mutex
	session map[string]bool
}

func (v *voiceCallFlags) set(sessionID string) {
	if sessionID == "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.session == nil {
		v.session = map[string]bool{}
	}
	v.session[sessionID] = true
}

func (v *voiceCallFlags) take(sessionID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.session == nil {
		return false
	}
	ok := v.session[sessionID]
	delete(v.session, sessionID)
	return ok
}

// has reports whether the turn is flagged without clearing it, and takeKey
// clears a queued-message flag once it has been notified to its turn (so the
// map cannot grow unbounded for steers the drain never sees).
func (v *voiceCallFlags) has(sessionID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.session[sessionID]
}

func (v *voiceCallFlags) takeKey(key string) {
	if key == "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.session, key)
}

// dropThread clears any flag left for a session (queued steers whose drain
// never consumed them) when the turn settles.
func (v *voiceCallFlags) dropThread(sessionID string) {
	v.takeKey(sessionID)
}

// --- the start context ---------------------------------------------------------

type voiceCtxKey struct{}

func withVoiceCall(ctx context.Context, on bool) context.Context {
	if !on {
		return ctx
	}
	return context.WithValue(ctx, voiceCtxKey{}, true)
}

func voiceCallFrom(ctx context.Context) bool {
	on, _ := ctx.Value(voiceCtxKey{}).(bool)
	return on
}

// voicePrompt wraps the model-facing prompt with the brevity hint. Session.Task
// and the durable transcript keep the operator's exact words; only this string
// changes, so every harness (native, antigravity, claude-code, opencode) sees
// it through harness.TurnSpec.Prompt without any per-harness work.
func voicePrompt(prompt string) string {
	return voiceCallBrevityHint + "\n\n" + prompt
}
