// P13 (D44) — Scheduling (interval, fixed_time & webhook tasks).
//
// Persistent recurring and webhook-triggered work that survives server
// restarts, built directly on top of P14's one-time secretRef handoff for
// webhook HMAC signing (zero signing secrets or raw webhook URL tokens ever
// enter state.sqlite, events, or logs).
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Ratified D44 §7 constants.
const (
	schedMaxPerProject       = 20
	schedMaxServerWide       = 100
	schedTickInterval        = 1 * time.Second
	schedPruneInterval       = 1 * time.Hour
	schedRunRetention        = 30 * 24 * time.Hour
	schedMaxConcurrent       = 4
	schedWebhookMaxBodyBytes = 256 * 1024 // 256 KiB
	schedWebhookRateLimit    = 30         // requests per minute per webhook
	schedWebhookRateWindow   = 1 * time.Minute
	schedKeychainPrefix      = "webhook/"
	// schedWebhookDefaultMaxAgeMinutes is the replay window enforced at
	// webhook ingress when the task leaves maxDeliveryAgeMinutes unset
	// (Wave B1, Audit #4 P0-2).
	schedWebhookDefaultMaxAgeMinutes = 60
	// schedWebhookFutureSkew tolerates modest clock skew on delivery
	// timestamps before rejecting a future-dated webhook as a forgery.
	schedWebhookFutureSkew = 2 * time.Minute
)

type schedulerState struct {
	createMu sync.Mutex // serializes cap check + task creation

	mu            sync.Mutex
	closing       bool
	wg            sync.WaitGroup
	poke          chan struct{}
	sem           chan struct{}
	now           func() time.Time
	tickInterval  time.Duration
	minIntervalMs int64
	rateLimit     int

	rateMu      sync.Mutex
	rateWindows map[string][]time.Time
}

func newSchedulerState() *schedulerState {
	return &schedulerState{
		poke:          make(chan struct{}, 1),
		sem:           make(chan struct{}, schedMaxConcurrent),
		tickInterval:  schedTickInterval,
		minIntervalMs: schedMinIntervalMsDefault,
		rateLimit:     schedWebhookRateLimit,
		rateWindows:   map[string][]time.Time{},
	}
}

func (st *schedulerState) nowUTC() time.Time {
	st.mu.Lock()
	fn := st.now
	st.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (st *schedulerState) nowRFC3339() string {
	return st.nowUTC().Format(time.RFC3339)
}

func (st *schedulerState) getTickInterval() time.Duration {
	st.mu.Lock()
	d := st.tickInterval
	st.mu.Unlock()
	if d <= 0 {
		return schedTickInterval
	}
	return d
}

func (st *schedulerState) getMinIntervalMs() int64 {
	st.mu.Lock()
	n := st.minIntervalMs
	st.mu.Unlock()
	if n <= 0 {
		return schedMinIntervalMsDefault
	}
	return n
}

func (st *schedulerState) getRateLimit() int {
	st.mu.Lock()
	n := st.rateLimit
	st.mu.Unlock()
	if n <= 0 {
		return schedWebhookRateLimit
	}
	return n
}

func (st *schedulerState) notify() {
	select {
	case st.poke <- struct{}{}:
	default:
	}
}

func (st *schedulerState) allowWebhookRequest(taskID string, nowT time.Time) bool {
	limit := st.getRateLimit()
	cutoff := nowT.Add(-schedWebhookRateWindow)
	st.rateMu.Lock()
	defer st.rateMu.Unlock()
	prev := st.rateWindows[taskID]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		st.rateWindows[taskID] = kept
		return false
	}
	kept = append(kept, nowT)
	st.rateWindows[taskID] = kept
	return true
}

// webhookTimestampHeaderCandidates are the conventional delivery-timestamp
// headers probed (in order) for replay-window enforcement (Audit #4 P0-2).
var webhookTimestampHeaderCandidates = []string{
	"X-Webhook-Timestamp",
	"X-Signature-Timestamp",
	"Date",
}

// webhookTimestampKeys are the payload JSON fields probed for a delivery
// timestamp when no header carries one.
var webhookTimestampKeys = []string{
	"timestamp",
	"sent_at",
	"sentAt",
	"delivered_at",
	"deliveredAt",
	"created_at",
	"createdAt",
}

// parseWebhookDeliveryTimestamp parses the epoch-seconds, epoch-milliseconds,
// RFC3339, or RFC1123 (Date header) forms senders conventionally use.
func parseWebhookDeliveryTimestamp(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs > 1_000000000000 { // epoch milliseconds
			return time.UnixMilli(secs).UTC(), true
		}
		return time.Unix(secs, 0).UTC(), true
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, time.RFC1123, time.RFC1123Z, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// webhookPayloadTimestamp extracts a delivery timestamp from a JSON payload.
func webhookPayloadTimestamp(body []byte) (time.Time, bool) {
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") {
		return time.Time{}, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return time.Time{}, false
	}
	for _, key := range webhookTimestampKeys {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var str string
		if json.Unmarshal(raw, &str) == nil {
			if t, ok := parseWebhookDeliveryTimestamp(str); ok {
				return t, true
			}
			continue
		}
		var num float64
		if json.Unmarshal(raw, &num) == nil {
			if t, ok := parseWebhookDeliveryTimestamp(strconv.FormatFloat(num, 'f', -1, 64)); ok {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// webhookReplayTimestamps collects every delivery timestamp an incoming
// webhook advertises: each conventional header that carries a parseable
// value, plus the JSON payload timestamp. Enforcing the replay window
// against ALL of them (not just the first header) closes the dual-timestamp
// bypass: a captured signed delivery cannot hide a stale payload timestamp
// behind a fresh header (or vice versa).
func webhookReplayTimestamps(hdr http.Header, body []byte) []time.Time {
	var out []time.Time
	for _, h := range webhookTimestampHeaderCandidates {
		if v := strings.TrimSpace(hdr.Get(h)); v != "" {
			if t, ok := parseWebhookDeliveryTimestamp(v); ok {
				out = append(out, t)
			}
		}
	}
	if t, ok := webhookPayloadTimestamp(body); ok {
		out = append(out, t)
	}
	return out
}

// checkWebhookReplayWindow implements Audit #4 P0-2. It returns an error when
// any delivery timestamp (header or payload) is older than the task's replay
// window (maxDeliveryAgeMinutes, default schedWebhookDefaultMaxAgeMinutes) or
// implausibly in the future. Deliveries without any timestamp pass — there
// is no anchor to enforce against and rejecting them would break unsigned
// senders that never send one.
func (s *Server) checkWebhookReplayWindow(task storepkg.ScheduledTask, body []byte, hdr http.Header, nowT time.Time) error {
	stamps := webhookReplayTimestamps(hdr, body)
	if len(stamps) == 0 {
		return nil
	}
	maxAge := task.WebhookMaxDeliveryAgeMinutes()
	window := time.Duration(maxAge) * time.Minute
	if window <= 0 {
		window = schedWebhookDefaultMaxAgeMinutes * time.Minute
	}
	for _, ts := range stamps {
		age := nowT.Sub(ts)
		if age > window {
			return fmt.Errorf("webhook delivery is %s old, older than the %d minute replay window", age.Round(time.Second), maxAge)
		}
		if age < -schedWebhookFutureSkew {
			return errors.New("webhook delivery timestamp is in the future")
		}
	}
	return nil
}

func hashWebhookToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func mintWebhookToken() (rawToken, tokenHash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", errInternal("mint webhook token: " + err.Error())
	}
	raw := hex.EncodeToString(b[:])
	return raw, hashWebhookToken(raw), nil
}

func mintDedupeSuffix() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// modeName names an access-mode rank for audit payloads (never a secret).
func modeName(rank int) string {
	switch rank {
	case 1:
		return modeManaged
	case 2:
		return modeStandard
	case 3:
		return modeUnmanaged
	default:
		return "unknown"
	}
}

// --- Service types & views --------------------------------------------------

type createScheduledTaskInput struct {
	ProjectID           string
	CallingThreadID     string
	Title               string
	Prompt              string
	Schedule            any
	BindToCurrentThread *bool
	Enabled             *bool
	ClientRequestID     string
	// CreateScheduledThread (Backend PR A) opts the task IN to a dedicated
	// kind="scheduled" thread: the task is created unbound, and when a
	// Tomte-owned thread creates it the dedicated scheduled thread is
	// spawned up front so the Tomte's own thread stays untouched (strict
	// Tomte isolation). Zero value preserves today's behavior exactly.
	CreateScheduledThread bool
}

type createScheduledTaskResult struct {
	Task        storepkg.ScheduledTask
	Existing    bool
	WebhookPath string
	WebhookURL  string
	Notice      string
}

type updateScheduledTaskInput struct {
	CallingThreadID     string
	Title               *string
	Prompt              *string
	Schedule            any
	HasSchedule         bool
	Enabled             *bool
	BindToCurrentThread *bool
}

type scheduledTaskView struct {
	ScheduledTaskID     string  `json:"scheduled_task_id"`
	ID                  string  `json:"id"`
	ProjectID           string  `json:"project_id"`
	Title               string  `json:"title"`
	Prompt              string  `json:"prompt"`
	ScheduleType        string  `json:"schedule_type"`
	Schedule            any     `json:"schedule"`
	Enabled             bool    `json:"enabled"`
	BindToCurrentThread bool    `json:"bind_to_current_thread"`
	BoundThreadID       *string `json:"bound_thread_id,omitempty"`
	AccessMode          string  `json:"access_mode"`
	HarnessID           string  `json:"harness_id"`
	SignatureConfigured bool    `json:"signature_configured"`
	NextRunAt           *string `json:"next_run_at,omitempty"`
	LastRunAt           *string `json:"last_run_at,omitempty"`
	LastRunStatus       *string `json:"last_run_status,omitempty"`
	LastRunError        *string `json:"last_run_error,omitempty"`
	RunCount            int     `json:"run_count"`
	CreatedAt           string  `json:"created_at"`
	UpdatedAt           string  `json:"updated_at"`
}

func toScheduledTaskView(t storepkg.ScheduledTask) scheduledTaskView {
	var schedObj any
	_ = json.Unmarshal([]byte(t.ScheduleJSON), &schedObj)
	return scheduledTaskView{
		ScheduledTaskID:     t.ID,
		ID:                  t.ID,
		ProjectID:           t.ProjectID,
		Title:               t.Title,
		Prompt:              t.Prompt,
		ScheduleType:        t.ScheduleType,
		Schedule:            schedObj,
		Enabled:             t.Enabled,
		BindToCurrentThread: t.BindToCurrentThread,
		BoundThreadID:       t.BoundThreadID,
		AccessMode:          t.AccessMode,
		HarnessID:           t.HarnessID,
		SignatureConfigured: t.SignatureConfigured(),
		NextRunAt:           t.NextRunAt,
		LastRunAt:           t.LastRunAt,
		LastRunStatus:       t.LastRunStatus,
		LastRunError:        t.LastRunError,
		RunCount:            t.RunCount,
		CreatedAt:           t.CreatedAt,
		UpdatedAt:           t.UpdatedAt,
	}
}

// --- Core CRUD & run triggers -----------------------------------------------

func (s *Server) createScheduledTask(ctx context.Context, in createScheduledTaskInput) (createScheduledTaskResult, error) {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return createScheduledTaskResult{}, errInvalid("prompt is required")
	}

	var callingThread storepkg.Thread
	var hasCallingThread bool
	if strings.TrimSpace(in.CallingThreadID) != "" {
		th, ok := s.store.GetThread(strings.TrimSpace(in.CallingThreadID))
		if !ok {
			return createScheduledTaskResult{}, errNotFound("thread " + in.CallingThreadID)
		}
		callingThread = th
		hasCallingThread = true
	}

	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		if !hasCallingThread {
			return createScheduledTaskResult{}, errInvalid("projectId is required")
		}
		projectID = callingThread.ProjectID
	}
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return createScheduledTaskResult{}, errNotFound("project " + projectID)
	}
	if proj.ArchivedAt != nil {
		return createScheduledTaskResult{}, errConflict("project " + projectID + " is archived")
	}

	spec, err := parseScheduleSpec(in.Schedule, s.scheduler.getMinIntervalMs())
	if err != nil {
		return createScheduledTaskResult{}, err
	}

	// Default bindToCurrentThread: true when called from a thread in the same
	// project; false otherwise.
	sameProjectThread := hasCallingThread && callingThread.ProjectID == projectID
	bind := sameProjectThread
	if in.BindToCurrentThread != nil {
		bind = *in.BindToCurrentThread
		if bind && !sameProjectThread {
			return createScheduledTaskResult{}, errInvalid("bindToCurrentThread=true requires a thread belonging to project " + projectID)
		}
	}
	// CreateScheduledThread: an explicit dedicated scheduled thread wins over
	// both explicit and defaulted binding — the task must spawn onto its own
	// kind="scheduled" thread, never the caller's.
	dedicatedSched := in.CreateScheduledThread
	if dedicatedSched && bind {
		bind = false
	}
	var boundThreadID *string
	if bind && sameProjectThread {
		id := callingThread.ID
		boundThreadID = &id
	}

	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}

	clientReqID := strings.TrimSpace(in.ClientRequestID)

	// Validate signature.secretRef requirement up front before acquiring lock.
	if spec.Type == storepkg.ScheduleTypeWebhook && spec.Signature != nil && spec.Signature.SecretRef == "" {
		return createScheduledTaskResult{}, errInvalid("webhook signature.secretRef is required (call request_secret first)")
	}

	s.scheduler.createMu.Lock()
	defer s.scheduler.createMu.Unlock()

	if clientReqID != "" {
		if existing, ok := s.store.GetScheduledTaskByClientID(projectID, clientReqID); ok {
			return createScheduledTaskResult{Task: existing, Existing: true}, nil
		}
	}

	projCount, totalCount, err := s.store.CountScheduledTasks(projectID)
	if err != nil {
		return createScheduledTaskResult{}, err
	}
	if projCount >= schedMaxPerProject {
		return createScheduledTaskResult{}, errConflict(fmt.Sprintf("project %s already has %d scheduled tasks (max %d)", projectID, projCount, schedMaxPerProject))
	}
	if totalCount >= schedMaxServerWide {
		return createScheduledTaskResult{}, errConflict(fmt.Sprintf("server already has %d scheduled tasks (max %d)", totalCount, schedMaxServerWide))
	}

	taskID, err := s.store.NextScheduledTaskID()
	if err != nil {
		return createScheduledTaskResult{}, err
	}

	var (
		rawWebhookToken string
		whTokenHash     *string
		whSigHeader     *string
		whSigEncoding   *string
		whSigPrefix     *string
		whKeychainAcct  *string
	)
	if spec.Type == storepkg.ScheduleTypeWebhook {
		rawTok, tokHash, err := mintWebhookToken()
		if err != nil {
			return createScheduledTaskResult{}, err
		}
		rawWebhookToken = rawTok
		whTokenHash = &tokHash

		if spec.Signature != nil {
			if !hasCallingThread {
				return createScheduledTaskResult{}, errInvalid("thread context is required to consume signature.secretRef")
			}
			secretVal, err := s.ConsumeSecretRef(ctx, callingThread.ID, spec.Signature.SecretRef, "schedule_task:"+taskID)
			if err != nil {
				return createScheduledTaskResult{}, err
			}
			acct := schedKeychainPrefix + taskID
			if err := s.keychain.Set(acct, secretVal); err != nil {
				return createScheduledTaskResult{}, errUnavailable("keychain unavailable: " + scrubSecret(err.Error(), secretVal))
			}
			hdr := spec.Signature.Header
			enc := spec.Signature.Encoding
			pref := spec.Signature.Prefix
			whSigHeader = &hdr
			whSigEncoding = &enc
			whSigPrefix = &pref
			whKeychainAcct = &acct
		}
	}

	nowT := s.scheduler.nowUTC()
	ts := nowT.Format(time.RFC3339)

	var nextRunPtr *string
	if enabled && spec.Type != storepkg.ScheduleTypeWebhook {
		nextT, err := computeNextRun(spec, nowT)
		if err != nil {
			if whKeychainAcct != nil {
				_ = s.keychain.Delete(*whKeychainAcct)
			}
			return createScheduledTaskResult{}, err
		}
		ns := nextT.Format(time.RFC3339)
		nextRunPtr = &ns
	}

	accessMode := modeStandard
	harnessID := "native"
	var modelOverride, endpointID, effort *string
	var creatorThreadID *string
	if hasCallingThread {
		accessMode = callingThread.AccessMode
		harnessID = callingThread.HarnessID
		modelOverride = callingThread.ModelOverride
		endpointID = callingThread.EndpointID
		effort = callingThread.Effort
		creatorThreadID = &callingThread.ID
	}

	var cidPtr *string
	if clientReqID != "" {
		cidPtr = &clientReqID
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = deriveScheduleTitle(prompt)
	}

	task, existing, err := s.store.CreateScheduledTask(storepkg.ScheduledTask{
		ID:                     taskID,
		ProjectID:              projectID,
		BoundThreadID:          boundThreadID,
		BindToCurrentThread:    bind,
		ClientRequestID:        cidPtr,
		Title:                  title,
		Prompt:                 prompt,
		ScheduleType:           spec.Type,
		ScheduleJSON:           normalizedScheduleJSON(spec),
		Enabled:                enabled,
		ModelOverride:          modelOverride,
		EndpointID:             endpointID,
		Effort:                 effort,
		AccessMode:             accessMode,
		HarnessID:              harnessID,
		CreatedByThreadID:      creatorThreadID,
		WebhookTokenHash:       whTokenHash,
		WebhookSigHeader:       whSigHeader,
		WebhookSigEncoding:     whSigEncoding,
		WebhookSigPrefix:       whSigPrefix,
		WebhookKeychainAccount: whKeychainAcct,
		NextRunAt:              nextRunPtr,
		CreatedAt:              ts,
		UpdatedAt:              ts,
	})
	if err != nil {
		if whKeychainAcct != nil {
			_ = s.keychain.Delete(*whKeychainAcct)
		}
		return createScheduledTaskResult{}, err
	}
	if existing {
		if whKeychainAcct != nil {
			_ = s.keychain.Delete(*whKeychainAcct)
		}
		return createScheduledTaskResult{Task: task, Existing: true}, nil
	}

	s.emitScheduleLifecycle("schedule.created", task)
	s.scheduler.notify()

	res := createScheduledTaskResult{Task: task, Existing: false}

	// Backend PR A: CreateScheduledThread spawns the task's dedicated thread
	// (kind="scheduled") up front, so a scheduled task never runs on the
	// caller's thread — even when the caller is a Tomte, whose own schedule
	// keeps its own kind="tomte" thread. The task row is already persisted: a
	// spawn failure is reported, the task survives (retryable), never rolled back.
	if dedicatedSched {
		th, err := s.createThread(ctx, projectID, createThreadRequest{
			Title: strings.TrimSpace(title),
			Kind:  storepkg.ThreadKindScheduled,
		})
		if err != nil {
			res.Notice = "scheduled task created, but its dedicated scheduled thread failed to spawn: " + err.Error()
			return res, nil
		}
		id := th.ID
		task.BoundThreadID = &id
		if err := s.store.UpdateScheduledTaskBinding(task.ID, &id, true); err != nil {
			return createScheduledTaskResult{}, err
		}
		res.Task.BoundThreadID = &id
		res.Task.BindToCurrentThread = true
		s.event("schedule.thread_bound", eventRefs{projectID: projectID, threadID: id}, map[string]any{
			"task_id":          task.ID,
			"bound_thread_id":  id,
			"create_scheduled": true,
		})
	}

	if spec.Type == storepkg.ScheduleTypeWebhook && rawWebhookToken != "" {
		res.WebhookPath = "/webhooks/" + rawWebhookToken
		if s.cfg.PublicURL != "" {
			res.WebhookURL = s.cfg.PublicURL + res.WebhookPath
		} else {
			res.Notice = "HIRDFORGE_WORKBENCH_PUBLIC_URL is not configured; set it for external webhook delivery."
		}
	}
	return res, nil
}

func (s *Server) updateScheduledTask(ctx context.Context, taskID string, in updateScheduledTaskInput) (storepkg.ScheduledTask, string, error) {
	task, ok := s.store.GetScheduledTask(taskID)
	if !ok {
		return storepkg.ScheduledTask{}, "", errNotFound("scheduled task " + taskID)
	}

	if in.Title != nil {
		task.Title = strings.TrimSpace(*in.Title)
	}
	if in.Prompt != nil {
		p := strings.TrimSpace(*in.Prompt)
		if p == "" {
			return storepkg.ScheduledTask{}, "", errInvalid("prompt cannot be empty")
		}
		task.Prompt = p
	}
	if in.BindToCurrentThread != nil {
		bind := *in.BindToCurrentThread
		if bind {
			if task.BoundThreadID == nil || *task.BoundThreadID == "" {
				if in.CallingThreadID != "" {
					if th, ok := s.store.GetThread(in.CallingThreadID); ok && th.ProjectID == task.ProjectID {
						id := th.ID
						task.BoundThreadID = &id
					}
				}
			}
			if task.BoundThreadID == nil || *task.BoundThreadID == "" {
				return storepkg.ScheduledTask{}, "", errInvalid("cannot set bindToCurrentThread=true without a bound thread in project " + task.ProjectID)
			}
		}
		task.BindToCurrentThread = bind
	}
	if in.Enabled != nil {
		task.Enabled = *in.Enabled
	}

	var (
		newRawWebhookToken string
		deleteOldKeychain  string
		newKeychainAcct    string
		recomputeNext      = in.Enabled != nil
	)

	currentSpec, _ := parseScheduleSpec(task.ScheduleJSON, 1)
	if in.HasSchedule {
		spec, err := parseScheduleSpec(in.Schedule, s.scheduler.getMinIntervalMs())
		if err != nil {
			return storepkg.ScheduledTask{}, "", err
		}
		task.ScheduleType = spec.Type
		task.ScheduleJSON = normalizedScheduleJSON(spec)
		currentSpec = spec
		recomputeNext = true

		if spec.Type != storepkg.ScheduleTypeWebhook {
			if task.WebhookKeychainAccount != nil && *task.WebhookKeychainAccount != "" {
				deleteOldKeychain = *task.WebhookKeychainAccount
			}
			task.WebhookTokenHash = nil
			task.WebhookSigHeader = nil
			task.WebhookSigEncoding = nil
			task.WebhookSigPrefix = nil
			task.WebhookKeychainAccount = nil
		} else {
			if task.WebhookTokenHash == nil || *task.WebhookTokenHash == "" {
				rawTok, tokHash, err := mintWebhookToken()
				if err != nil {
					return storepkg.ScheduledTask{}, "", err
				}
				newRawWebhookToken = rawTok
				task.WebhookTokenHash = &tokHash
			}
			if spec.ClearSignature {
				if task.WebhookKeychainAccount != nil && *task.WebhookKeychainAccount != "" {
					deleteOldKeychain = *task.WebhookKeychainAccount
				}
				task.WebhookSigHeader = nil
				task.WebhookSigEncoding = nil
				task.WebhookSigPrefix = nil
				task.WebhookKeychainAccount = nil
			} else if spec.Signature != nil {
				if spec.Signature.SecretRef != "" {
					refThread := strings.TrimSpace(in.CallingThreadID)
					if refThread == "" && task.BoundThreadID != nil {
						refThread = *task.BoundThreadID
					}
					if refThread == "" {
						return storepkg.ScheduledTask{}, "", errInvalid("thread context is required to consume signature.secretRef")
					}
					secretVal, err := s.ConsumeSecretRef(ctx, refThread, spec.Signature.SecretRef, "update_scheduled_task:"+task.ID)
					if err != nil {
						return storepkg.ScheduledTask{}, "", err
					}
					acct := schedKeychainPrefix + task.ID
					if err := s.keychain.Set(acct, secretVal); err != nil {
						return storepkg.ScheduledTask{}, "", errUnavailable("keychain unavailable: " + scrubSecret(err.Error(), secretVal))
					}
					newKeychainAcct = acct
					task.WebhookKeychainAccount = &acct
				} else if task.WebhookKeychainAccount == nil || *task.WebhookKeychainAccount == "" {
					return storepkg.ScheduledTask{}, "", errInvalid("signature.secretRef is required to enable webhook signature verification")
				}
				hdr := spec.Signature.Header
				enc := spec.Signature.Encoding
				pref := spec.Signature.Prefix
				task.WebhookSigHeader = &hdr
				task.WebhookSigEncoding = &enc
				task.WebhookSigPrefix = &pref
			}
		}
	}

	nowT := s.scheduler.nowUTC()
	task.UpdatedAt = nowT.Format(time.RFC3339)

	if recomputeNext {
		if !task.Enabled || task.ScheduleType == storepkg.ScheduleTypeWebhook {
			task.NextRunAt = nil
		} else {
			nextT, err := computeNextRun(currentSpec, nowT)
			if err != nil {
				return storepkg.ScheduledTask{}, "", err
			}
			ns := nextT.Format(time.RFC3339)
			task.NextRunAt = &ns
		}
	}

	updated, err := s.store.UpdateScheduledTask(task)
	if err != nil {
		if newKeychainAcct != "" {
			_ = s.keychain.Delete(newKeychainAcct)
		}
		return storepkg.ScheduledTask{}, "", err
	}
	if deleteOldKeychain != "" && deleteOldKeychain != newKeychainAcct {
		_ = s.keychain.Delete(deleteOldKeychain)
	}

	s.emitScheduleLifecycle("schedule.updated", updated)
	s.scheduler.notify()
	return updated, newRawWebhookToken, nil
}

// deleteScheduledTask deletes the task, its webhook keychain account, and
// cleans up an orphaned dedicated scheduled thread (see
// cleanupOrphanScheduledThread). Shared by the DELETE handler, the
// delete_scheduled_task tool, and Tomte deletion.
func (s *Server) deleteScheduledTask(ctx context.Context, taskID string) (storepkg.ScheduledTask, error) {
	deleted, err := s.store.DeleteScheduledTask(taskID)
	if err != nil {
		return storepkg.ScheduledTask{}, err
	}
	if deleted.WebhookKeychainAccount != nil && *deleted.WebhookKeychainAccount != "" {
		_ = s.keychain.Delete(*deleted.WebhookKeychainAccount)
	}
	s.cleanupOrphanScheduledThread(ctx, deleted)
	s.emitScheduleLifecycle("schedule.deleted", deleted)
	return deleted, nil
}

// cleanupOrphanScheduledThread archives a task's dedicated
// kind="scheduled" thread when the task is deleted, so the SCHEDULED sidebar
// never keeps an orphan idle stub. The thread is archived only when ALL of:
//
//   - a) its kind == "scheduled",
//   - b) it has zero turns (if a run happened, it carries history and is kept)
//     and is not actively running a session, and
//   - c) no OTHER remaining scheduled task references it.
//
// Any failure is quiet: the task row is already deleted and a stubborn
// thread must never block or fail the delete.
func (s *Server) cleanupOrphanScheduledThread(ctx context.Context, task storepkg.ScheduledTask) {
	bound := ""
	if task.BoundThreadID != nil {
		bound = strings.TrimSpace(*task.BoundThreadID)
	}
	if bound == "" {
		return
	}
	th, ok := s.store.GetThread(bound)
	if !ok || th.Kind != storepkg.ThreadKindScheduled || th.ArchivedAt != nil {
		return
	}
	// (b) zero turns and not running: a thread that already ran keeps its
	// conversation history; a live session must not be archived mid-turn.
	if len(s.store.ListTurns(bound)) > 0 {
		return
	}
	if _, live := s.runningSession(bound); live {
		return
	}
	// (c) not referenced by any remaining task.
	for _, other := range s.store.ListScheduledTasks(task.ProjectID) {
		if other.ID == task.ID {
			continue
		}
		if other.BoundThreadID != nil && strings.TrimSpace(*other.BoundThreadID) == bound {
			return
		}
	}
	// Archive with the same cleanup the archive handler performs (loop stop,
	// policy lease revoke, watches, secrets, questions, queue, preview).
	_ = s.stopThreadLoop(ctx, bound)
	if err := s.withThreadPolicyMutation(bound, "scheduled_task_deleted", func() error {
		return s.store.ArchiveThread(bound)
	}); err != nil {
		return
	}
	s.cleanupArchivedThread(bound, "scheduled task deleted")
	s.event("thread.archived", eventRefs{threadID: bound}, map[string]any{
		"reason": "scheduled task deleted",
	})
}

// checkScheduledTaskProjectAccess enforces Audit #4 P1-4: an agent-tool call
// may only touch a scheduled task that belongs to the CALLING thread's own
// project. A depth-0 thread in project A must never trigger, update, or
// delete a task belonging to project B by ID. An empty callingThreadID
// (legacy direct constructions, internal callers) skips the check — the
// operator REST surface is separately authenticated.
func (s *Server) checkScheduledTaskProjectAccess(callingThreadID, taskID, action string) error {
	caller := strings.TrimSpace(callingThreadID)
	if caller == "" {
		return nil
	}
	th, ok := s.store.GetThread(caller)
	if !ok {
		return errForbidden("thread " + caller + " not found: cannot " + action)
	}
	task, ok := s.store.GetScheduledTask(strings.TrimSpace(taskID))
	if !ok {
		return errNotFound("scheduled task " + taskID)
	}
	if task.ProjectID != th.ProjectID {
		s.event("schedule.cross_project_denied", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
			"task_id":         task.ID,
			"task_project_id": task.ProjectID,
			"caller_thread":   th.ID,
			"action":          action,
		})
		return errForbidden("scheduled task " + task.ID + " belongs to project " + task.ProjectID +
			", not the caller's project " + th.ProjectID + ": " + action + " refused")
	}
	return nil
}

func (s *Server) runScheduledTaskNow(ctx context.Context, taskID string) (storepkg.ScheduledTaskRun, error) {
	task, ok := s.store.GetScheduledTask(taskID)
	if !ok {
		return storepkg.ScheduledTaskRun{}, errNotFound("scheduled task " + taskID)
	}
	nowStr := s.scheduler.nowRFC3339()
	run, _, err := s.store.CreateScheduledTaskRun(storepkg.ScheduledTaskRun{
		TaskID:         task.ID,
		ProjectID:      task.ProjectID,
		Trigger:        storepkg.ScheduleTriggerManual,
		DedupeKey:      "manual:" + nowStr + ":" + mintDedupeSuffix(),
		State:          storepkg.ScheduleRunPending,
		RenderedPrompt: task.Prompt,
		CreatedAt:      nowStr,
	})
	if err != nil {
		return storepkg.ScheduledTaskRun{}, err
	}
	return s.dispatchScheduledRun(ctx, task, run), nil
}

// --- Dispatch, recovery & scheduler loop ------------------------------------

func (s *Server) dispatchScheduledRun(ctx context.Context, task storepkg.ScheduledTask, run storepkg.ScheduledTaskRun) storepkg.ScheduledTaskRun {
	if ctx == nil {
		ctx = s.bgContext()
	}
	nowStr := s.scheduler.nowRFC3339()
	isTimer := run.Trigger == storepkg.ScheduleTriggerInterval || run.Trigger == storepkg.ScheduleTriggerFixedTime

	markFailed := func(reason string) storepkg.ScheduledTaskRun {
		_ = s.store.MarkScheduledRunFailed(run.ID, task.ID, reason, nowStr)
		run.State = storepkg.ScheduleRunFailed
		run.Error = &reason
		run.DispatchedAt = &nowStr
		s.emitScheduleRun(task, run)
		return run
	}
	markSkipped := func(reason string) storepkg.ScheduledTaskRun {
		_ = s.store.MarkScheduledRunSkipped(run.ID, task.ID, reason, nowStr)
		run.State = storepkg.ScheduleRunSkipped
		run.Error = &reason
		run.DispatchedAt = &nowStr
		s.emitScheduleRun(task, run)
		return run
	}
	markDispatched := func(threadID, turnID string) storepkg.ScheduledTaskRun {
		_ = s.store.MarkScheduledRunDispatched(run.ID, task.ID, threadID, turnID, nowStr)
		run.State = storepkg.ScheduleRunDispatched
		run.ThreadID = &threadID
		if turnID != "" {
			run.TurnID = &turnID
		}
		run.DispatchedAt = &nowStr
		s.emitScheduleRun(task, run)
		return run
	}

	// Four modes: a paused Tomte's schedule never fires a turn, whatever the
	// trigger (timer tick, manual run, run_scheduled_task_now tool, webhook, or
	// startup replay of a pending run). Pause also disables the task, so this
	// is the backstop for a race or a re-enabled row. The run is recorded as
	// skipped and the skipped-run event is emitted — loud, not silent. A timer
	// tick has already advanced next_run_at when it claimed the run, so this
	// never spins.
	if s.isTomtePausedForSchedule(task.ID) {
		return markSkipped("tomte is paused")
	}

	// Case 1: Bound to an existing thread.
	if task.BindToCurrentThread && task.BoundThreadID != nil && *task.BoundThreadID != "" {
		tid := *task.BoundThreadID
		th, ok := s.store.GetThread(tid)
		if !ok {
			return markFailed("bound thread " + tid + " not found")
		}
		if th.ArchivedAt != nil {
			return markFailed("bound thread " + tid + " is archived")
		}

		// Busy bound-thread overlap policy (D44 §7.5):
		// timer runs skip; webhook & manual runs enqueue via tryEnqueue.
		if s.liveHost(tid) != nil {
			if isTimer {
				return markSkipped("bound thread busy")
			}
			if s.tryEnqueue(tid, run.RenderedPrompt) {
				turnID, _, _ := s.runningTurn(tid)
				return markDispatched(tid, turnID)
			}
		}

		// Start a full durable turn inheriting the bound thread's selectors
		// and access_mode (never escalating privileges).
		ses, err := s.startTurn(ctx, tid, run.RenderedPrompt, "", "", nil)
		if err != nil {
			var ce errConflict
			if errors.As(err, &ce) {
				if isTimer {
					return markSkipped("bound thread busy")
				}
				if s.tryEnqueue(tid, run.RenderedPrompt) {
					turnID, _, _ := s.runningTurn(tid)
					return markDispatched(tid, turnID)
				}
			}
			return markFailed(err.Error())
		}
		turnID := s.turnIDForSession(tid, ses.ID)
		return markDispatched(tid, turnID)
	}

	// Case 2: Spawn a fresh top-level thread inheriting the snapshotted
	// selectors and access_mode (never escalating privileges).
	proj, ok := s.store.GetProject(task.ProjectID)
	if !ok || proj.ArchivedAt != nil {
		return markFailed("project " + task.ProjectID + " not found or archived")
	}

	// Audit #4 P0-1: never dispatch with the task's possibly stale
	// access_mode. Clamp to the minimum of the task's mode, the creating
	// thread's CURRENT mode (when it still exists), and the server maximum.
	effectiveMode := s.clampScheduledAccessMode(task)
	if effectiveMode != task.AccessMode {
		s.event("schedule.access_mode.clamped", eventRefs{projectID: task.ProjectID}, map[string]any{
			"task_id":        task.ID,
			"run_id":         run.ID,
			"task_mode":      task.AccessMode,
			"effective_mode": effectiveMode,
		})
	}

	title := task.Title
	if title == "" {
		title = "Scheduled run"
	}
	modelOverride := ""
	if task.ModelOverride != nil {
		modelOverride = *task.ModelOverride
	}
	newTh, err := s.createThread(ctx, task.ProjectID, createThreadRequest{
		Title:         title,
		ModelOverride: modelOverride,
		HarnessID:     task.HarnessID,
	})
	if err != nil {
		return markFailed("create thread: " + err.Error())
	}

	// Backend PR A: a fresh scheduled-run thread carries the dedicated
	// "scheduled" kind so it is cleanly distinguishable on the wire. Tomte
	// schedules keep their own kind (isolation) — they never carry it.
	if !s.isTomteSchedule(task.ID) {
		newTh.Kind = storepkg.ThreadKindScheduled
	}

	// Apply snapshotted endpoint and effort before starting turn; the
	// access_mode is the CLAMPED effectiveMode, never the raw stale task
	// snapshot (Audit #4 P0-1). The thread kind always rides along: persist
	// via UpdateThread whenever the kind changed so it never lands untagged.
	if task.EndpointID != nil || task.Effort != nil || effectiveMode != newTh.AccessMode || newTh.Kind == storepkg.ThreadKindScheduled {
		newTh.EndpointID = task.EndpointID
		newTh.Effort = task.Effort
		if effectiveMode != "" {
			newTh.AccessMode = effectiveMode
		}
		if err := s.store.UpdateThread(newTh); err != nil {
			return markFailed("configure scheduled thread: " + err.Error())
		}
	}

	ses, err := s.startTurn(ctx, newTh.ID, run.RenderedPrompt, "", newTh.AccessMode, nil)
	if err != nil {
		return markFailed(err.Error())
	}
	turnID := s.turnIDForSession(newTh.ID, ses.ID)
	return markDispatched(newTh.ID, turnID)
}

// schedDispatchMaxAccessMode is the server maximum a scheduled run may ever
// reach: unmanaged. A task created under a broader era or an operator-edited
// row can never widen beyond the lattice ceiling at dispatch.
const schedDispatchMaxAccessMode = 3

// clampScheduledAccessMode implements Audit #4 P0-1: the effective dispatch
// access_mode is the MINIMUM (least privilege) of
//   - the task's snapshotted access_mode,
//   - the creating thread's CURRENT access_mode when it still exists
//     (v28 created_by_thread_id; tightened modes since creation win),
//   - the server maximum (modeUnmanaged).
//
// An empty or unknown task mode falls back to the creator's mode; a missing
// creator (pre-v28 row, deleted thread) falls back to the task snapshot.
func (s *Server) clampScheduledAccessMode(task storepkg.ScheduledTask) string {
	taskRank := accessModeRank(task.AccessMode)
	if taskRank == 0 {
		taskRank = accessModeRank(modeStandard)
	}
	if taskRank > schedDispatchMaxAccessMode {
		taskRank = schedDispatchMaxAccessMode
	}
	creatorRank := 0
	if task.CreatedByThreadID != nil && *task.CreatedByThreadID != "" {
		if th, ok := s.store.GetThread(*task.CreatedByThreadID); ok {
			creatorRank = accessModeRank(th.AccessMode)
			if creatorRank > schedDispatchMaxAccessMode {
				creatorRank = schedDispatchMaxAccessMode
			}
		}
	}
	effective := taskRank
	if creatorRank > 0 && creatorRank < taskRank {
		effective = creatorRank
	}
	return modeName(effective)
}

func (s *Server) processDueScheduledTasks(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	nowT := s.scheduler.nowUTC()
	nowStr := nowT.Format(time.RFC3339)
	due := s.store.ListDueScheduledTasks(nowStr, 32)
	for _, task := range due {
		if task.NextRunAt == nil {
			continue
		}
		spec, err := parseScheduleSpec(task.ScheduleJSON, 1)
		if err != nil {
			continue
		}
		nextT, err := computeNextRun(spec, nowT)
		if err != nil {
			continue
		}
		expectedNext := *task.NextRunAt
		newNext := nextT.Format(time.RFC3339)

		run, claimed, err := s.store.ClaimScheduledTaskTick(task.ID, expectedNext, newNext, storepkg.ScheduledTaskRun{
			TaskID:         task.ID,
			ProjectID:      task.ProjectID,
			Trigger:        task.ScheduleType,
			DedupeKey:      "timer:" + expectedNext,
			State:          storepkg.ScheduleRunPending,
			RenderedPrompt: task.Prompt,
			ScheduledFor:   &expectedNext,
			CreatedAt:      nowStr,
		})
		if err != nil {
			s.logf("scheduler: claim tick %s: %v", task.ID, err)
			continue
		}
		if !claimed {
			continue
		}
		// A paused Tomte's tick is skipped synchronously (dispatch records the
		// skipped run and event without a turn); the tick is already claimed,
		// so next_run_at has advanced and it never spins.
		if s.isTomtePausedForSchedule(task.ID) {
			s.dispatchScheduledRun(ctx, task, run)
			continue
		}
		s.dispatchScheduledRunAsync(ctx, task, run)
	}
}

func (s *Server) dispatchScheduledRunAsync(ctx context.Context, task storepkg.ScheduledTask, run storepkg.ScheduledTaskRun) {
	if ctx.Err() != nil {
		return
	}
	s.scheduler.mu.Lock()
	if s.scheduler.closing {
		s.scheduler.mu.Unlock()
		return
	}
	s.scheduler.wg.Add(1)
	s.scheduler.mu.Unlock()
	go func() {
		defer s.scheduler.wg.Done()
		select {
		case s.scheduler.sem <- struct{}{}:
			defer func() { <-s.scheduler.sem }()
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		s.dispatchScheduledRun(ctx, task, run)
	}()
}

// recoverScheduledTasks runs on startup (s.recover()):
//  1. Advances overdue enabled timer tasks strictly into the future with 0
//     catch-up runs (D44 §7.1: restarting never triggers stale bursts).
//  2. Drains any pending scheduled_task_runs committed right before a crash.
func (s *Server) recoverScheduledTasks() {
	nowT := s.scheduler.nowUTC()
	nowStr := nowT.Format(time.RFC3339)
	advanced, err := s.store.AdvanceOverdueScheduledTasks(nowStr, func(task storepkg.ScheduledTask) string {
		spec, err := parseScheduleSpec(task.ScheduleJSON, 1)
		if err != nil {
			return ""
		}
		nextT, err := computeNextRun(spec, nowT)
		if err != nil {
			return ""
		}
		return nextT.Format(time.RFC3339)
	})
	if err != nil {
		s.logf("persist.recovery.scheduler_advance_failed: %v", err)
	} else if advanced > 0 {
		s.event("persist.recovery.scheduled_tasks_advanced", eventRefs{}, map[string]any{"count": advanced})
	}
}

func (s *Server) startScheduler() {
	ctx := s.bgContext()
	// Drain any pending scheduled_task_runs left by a crash between commit
	// and turn launch (now that bgCtx is live).
	for _, run := range s.store.ListPendingScheduledRuns() {
		task, ok := s.store.GetScheduledTask(run.TaskID)
		if !ok {
			_ = s.store.MarkScheduledRunFailed(run.ID, run.TaskID, "scheduled task deleted before dispatch", s.scheduler.nowRFC3339())
			continue
		}
		s.dispatchScheduledRunAsync(ctx, task, run)
	}

	interval := s.scheduler.getTickInterval()
	s.scheduler.mu.Lock()
	if s.scheduler.closing {
		s.scheduler.mu.Unlock()
		return
	}
	s.scheduler.wg.Add(1)
	s.scheduler.mu.Unlock()
	go func() {
		defer s.scheduler.wg.Done()
		ticker := time.NewTicker(interval)
		pruneTicker := time.NewTicker(schedPruneInterval)
		defer ticker.Stop()
		defer pruneTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				s.processDueScheduledTasks(ctx)
			case <-s.scheduler.poke:
				if ctx.Err() != nil {
					return
				}
				s.processDueScheduledTasks(ctx)
			case <-pruneTicker.C:
				if ctx.Err() != nil {
					return
				}
				cutoff := s.scheduler.nowUTC().Add(-schedRunRetention).Format(time.RFC3339)
				if _, err := s.store.PruneOldScheduledRuns(cutoff); err != nil {
					s.logf("scheduler: prune runs: %v", err)
				}
			}
		}
	}()
}

// drainScheduler waits for the scheduler ticker and any in-flight scheduled
// dispatches to exit before Server.Close closes SQLite, preventing
// "sql: database is closed" panics on shutdown.
func (s *Server) drainScheduler() {
	if s.scheduler == nil {
		return
	}
	s.scheduler.mu.Lock()
	s.scheduler.closing = true
	s.scheduler.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.scheduler.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(serverShutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.logf("shutdown.scheduler_not_settled: scheduler goroutines did not finish within %s", serverShutdownTimeout)
	}
}

// --- Events -----------------------------------------------------------------

func (s *Server) emitScheduleLifecycle(kind string, task storepkg.ScheduledTask) {
	payload := map[string]any{
		"task_id":              task.ID,
		"project_id":           task.ProjectID,
		"title":                task.Title,
		"schedule_type":        task.ScheduleType,
		"enabled":              task.Enabled,
		"signature_configured": task.SignatureConfigured(),
	}
	if task.NextRunAt != nil {
		payload["next_run_at"] = *task.NextRunAt
	}
	refs := eventRefs{projectID: task.ProjectID}
	if task.BoundThreadID != nil && *task.BoundThreadID != "" {
		refs.threadID = *task.BoundThreadID
		s.emitThreadEvent(*task.BoundThreadID, nil, kind, payload)
	}
	s.event(kind, refs, payload)
}

func (s *Server) emitScheduleRun(task storepkg.ScheduledTask, run storepkg.ScheduledTaskRun) {
	payload := map[string]any{
		"task_id": task.ID,
		"run_id":  run.ID,
		"trigger": run.Trigger,
		"state":   run.State,
	}
	if run.ThreadID != nil {
		payload["thread_id"] = *run.ThreadID
	}
	if run.TurnID != nil {
		payload["turn_id"] = *run.TurnID
	}
	if run.Error != nil {
		payload["error"] = *run.Error
	}
	refs := eventRefs{projectID: task.ProjectID}
	targetThread := ""
	if run.ThreadID != nil && *run.ThreadID != "" {
		targetThread = *run.ThreadID
	} else if task.BoundThreadID != nil && *task.BoundThreadID != "" {
		targetThread = *task.BoundThreadID
	}
	if targetThread != "" {
		refs.threadID = targetThread
		s.emitThreadEvent(targetThread, nil, "schedule.run", payload)
	}
	s.event("schedule.run", refs, payload)
}

func deriveScheduleTitle(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	line = strings.TrimSpace(line)
	if len(line) > 64 {
		line = strings.TrimSpace(line[:64]) + "…"
	}
	if line == "" {
		return "Scheduled task"
	}
	return line
}

// --- Operator REST handlers (P13 §1.2, behind /api/* auth) ------------------

func (s *Server) handleListProjectScheduledTasks(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if _, ok := s.store.GetProject(projectID); !ok {
		mapAPIError(w, errNotFound("project "+projectID))
		return
	}
	tasks := s.store.ListScheduledTasks(projectID)
	out := make([]scheduledTaskView, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, toScheduledTaskView(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"scheduled_tasks": out})
}

func (s *Server) handleCreateProjectScheduledTask(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	var req struct {
		Title               string          `json:"title"`
		Prompt              string          `json:"prompt"`
		Schedule            json.RawMessage `json:"schedule"`
		BoundThreadID       string          `json:"bound_thread_id"`
		ThreadID            string          `json:"thread_id"`
		BindToCurrentThread *bool           `json:"bind_to_current_thread"`
		Enabled             *bool           `json:"enabled"`
		ClientRequestID     string          `json:"client_request_id"`
		CreateScheduled     bool            `json:"create_scheduled_thread"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	tid := strings.TrimSpace(req.BoundThreadID)
	if tid == "" {
		tid = strings.TrimSpace(req.ThreadID)
	}
	res, err := s.createScheduledTask(r.Context(), createScheduledTaskInput{
		ProjectID:             projectID,
		CallingThreadID:       tid,
		Title:                 req.Title,
		Prompt:                req.Prompt,
		Schedule:              req.Schedule,
		BindToCurrentThread:   req.BindToCurrentThread,
		Enabled:               req.Enabled,
		ClientRequestID:       req.ClientRequestID,
		CreateScheduledThread: req.CreateScheduled,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	resp := map[string]any{
		"scheduled_task": toScheduledTaskView(res.Task),
		"existing":       res.Existing,
	}
	if res.WebhookPath != "" {
		resp["webhook_path"] = res.WebhookPath
	}
	if res.WebhookURL != "" {
		resp["webhook_url"] = res.WebhookURL
	}
	if res.Notice != "" {
		resp["notice"] = res.Notice
	}
	status := http.StatusCreated
	if res.Existing {
		status = http.StatusOK
	}
	writeJSON(w, status, resp)
}

func (s *Server) handleGetScheduledTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskId")
	task, ok := s.store.GetScheduledTask(taskID)
	if !ok {
		mapAPIError(w, errNotFound("scheduled task "+taskID))
		return
	}
	runs := s.store.ListScheduledTaskRuns(taskID, 20)
	writeJSON(w, http.StatusOK, map[string]any{
		"scheduled_task": toScheduledTaskView(task),
		"runs":           runs,
	})
}

func (s *Server) handleUpdateScheduledTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskId")
	var req struct {
		Title               *string         `json:"title"`
		Prompt              *string         `json:"prompt"`
		Schedule            json.RawMessage `json:"schedule"`
		Enabled             *bool           `json:"enabled"`
		BindToCurrentThread *bool           `json:"bind_to_current_thread"`
		ThreadID            string          `json:"thread_id"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	updated, rawTok, err := s.updateScheduledTask(r.Context(), taskID, updateScheduledTaskInput{
		CallingThreadID:     req.ThreadID,
		Title:               req.Title,
		Prompt:              req.Prompt,
		Schedule:            req.Schedule,
		HasSchedule:         len(req.Schedule) > 0,
		Enabled:             req.Enabled,
		BindToCurrentThread: req.BindToCurrentThread,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	resp := map[string]any{"scheduled_task": toScheduledTaskView(updated)}
	if rawTok != "" {
		resp["webhook_path"] = "/webhooks/" + rawTok
		if s.cfg.PublicURL != "" {
			resp["webhook_url"] = s.cfg.PublicURL + "/webhooks/" + rawTok
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDeleteScheduledTask(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskId")
	if _, err := s.deleteScheduledTask(r.Context(), taskID); err != nil {
		mapAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRunScheduledTaskNow(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskId")
	run, err := s.runScheduledTaskNow(r.Context(), taskID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run})
}

func (s *Server) handleListScheduledTaskRuns(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskId")
	if _, ok := s.store.GetScheduledTask(taskID); !ok {
		mapAPIError(w, errNotFound("scheduled task "+taskID))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"runs": s.store.ListScheduledTaskRuns(taskID, 50),
	})
}

// --- External Webhook Ingress (POST /webhooks/{token}, outside /api/*) ------

func (s *Server) handleWebhookIngress(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		writeJSON(w, http.StatusNotFound, apiError{Error: "webhook not found", Code: "not_found"})
		return
	}
	hash := hashWebhookToken(token)
	task, ok := s.store.GetScheduledTaskByWebhookHash(hash)
	if !ok || !task.Enabled || task.ScheduleType != storepkg.ScheduleTypeWebhook {
		// 404 for unknown or disabled webhook (P13 §1.2/§2.1: avoid leaking paused endpoints).
		s.event("schedule.webhook.rejected", eventRefs{}, map[string]any{"reason": "unknown or disabled webhook"})
		writeJSON(w, http.StatusNotFound, apiError{Error: "webhook not found", Code: "not_found"})
		return
	}

	nowT := s.scheduler.nowUTC()
	if !s.scheduler.allowWebhookRequest(task.ID, nowT) {
		s.event("schedule.webhook.rejected", eventRefs{projectID: task.ProjectID}, map[string]any{
			"task_id": task.ID,
			"reason":  "rate limit exceeded",
		})
		writeJSON(w, http.StatusTooManyRequests, apiError{Error: "webhook rate limit exceeded (max 30/min)", Code: "rate_limited"})
		return
	}

	// Enforce 256 KiB body size cap loudly with 413 (D44 §7.4).
	limited := http.MaxBytesReader(w, r.Body, schedWebhookMaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.event("schedule.webhook.rejected", eventRefs{projectID: task.ProjectID}, map[string]any{
				"task_id": task.ID,
				"reason":  "payload exceeds 256 KiB",
			})
			writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Error: "webhook payload exceeds 256 KiB limit", Code: "payload_too_large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, apiError{Error: "failed to read webhook body", Code: "invalid"})
		return
	}

	// Audit #4 P0-2: enforce the replay window at ingress. When a delivery
	// timestamp is present (X-Webhook-Timestamp / X-Signature-Timestamp /
	// Date header, or a timestamp field in the JSON payload) it must be no
	// older than MaxDeliveryAgeMinutes (default 60 when unset). A stale or
	// implausibly future-dated delivery is rejected loudly with an audit
	// event; deliveries without any timestamp pass (no header to anchor on).
	if replayErr := s.checkWebhookReplayWindow(task, body, r.Header, nowT); replayErr != nil {
		s.event("schedule.webhook.rejected", eventRefs{projectID: task.ProjectID}, map[string]any{
			"task_id": task.ID,
			"reason":  replayErr.Error(),
		})
		writeJSON(w, http.StatusUnauthorized, apiError{Error: replayErr.Error(), Code: "unauthorized"})
		return
	}

	// Verify HMAC-SHA256 when signature verification is configured.
	var sigHeader string
	if task.SignatureConfigured() {
		sigHeader = *task.WebhookSigHeader
		secret, kerr := s.keychain.Get(*task.WebhookKeychainAccount)
		if kerr != nil {
			s.event("schedule.webhook.rejected", eventRefs{projectID: task.ProjectID}, map[string]any{
				"task_id": task.ID,
				"reason":  "keychain unavailable",
			})
			writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "webhook signing keychain unavailable", Code: "unavailable"})
			return
		}
		var prefix, enc string
		if task.WebhookSigPrefix != nil {
			prefix = *task.WebhookSigPrefix
		}
		if task.WebhookSigEncoding != nil {
			enc = *task.WebhookSigEncoding
		}
		if !verifyWebhookHMAC(secret, body, r.Header.Get(sigHeader), prefix, enc) {
			s.event("schedule.webhook.rejected", eventRefs{projectID: task.ProjectID}, map[string]any{
				"task_id": task.ID,
				"reason":  "invalid signature",
			})
			writeJSON(w, http.StatusUnauthorized, apiError{Error: "invalid webhook signature", Code: "unauthorized"})
			return
		}
	}

	rendered := renderWebhookPrompt(task.Prompt, webhookTemplateContext{
		Method:          r.Method,
		Path:            "/webhooks/[redacted]",
		Query:           r.URL.Query(),
		Headers:         r.Header,
		Body:            body,
		SignatureHeader: sigHeader,
	})

	nowStr := nowT.Format(time.RFC3339)
	run, _, err := s.store.CreateScheduledTaskRun(storepkg.ScheduledTaskRun{
		TaskID:         task.ID,
		ProjectID:      task.ProjectID,
		Trigger:        storepkg.ScheduleTriggerWebhook,
		DedupeKey:      "webhook:" + nowStr + ":" + mintDedupeSuffix(),
		State:          storepkg.ScheduleRunPending,
		RenderedPrompt: rendered,
		CreatedAt:      nowStr,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}

	s.dispatchScheduledRunAsync(s.bgContext(), task, run)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run_id":  run.ID,
		"task_id": task.ID,
		"status":  "dispatched",
	})
}
