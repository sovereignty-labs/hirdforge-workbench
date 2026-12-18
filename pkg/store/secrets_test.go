package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSecretRequestLifecycleAndSingleUseCAS(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	nowT := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	reqExp := nowT.Add(10 * time.Minute).Format(time.RFC3339)
	refExp := nowT.Add(15 * time.Minute).Format(time.RFC3339)
	ts := nowT.Format(time.RFC3339)

	sesID := "s_1_abcd1234"
	cid := "cid-webhook-1"
	req, existing, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:        "t_1_aaaa1111",
		SessionID:       &sesID,
		ClientRequestID: &cid,
		Label:           "Webhook Secret",
		Reason:          "Sign outbound scheduled webhook",
		Placeholder:     "whsec_...",
		ExpiresAt:       reqExp,
		CreatedAt:       ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}
	if existing {
		t.Fatal("expected existing=false on first create")
	}
	if !strings.HasPrefix(req.ID, "sr_1_") || req.Status != SecretRequestPending {
		t.Fatalf("unexpected req: %+v", req)
	}

	// Idempotency: same (thread_id, client_request_id) returns the same row.
	dup, existing, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:        "t_1_aaaa1111",
		ClientRequestID: &cid,
		Label:           "Different Label",
		Reason:          "Different Reason",
		ExpiresAt:       reqExp,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest dup: %v", err)
	}
	if !existing || dup.ID != req.ID {
		t.Fatalf("expected existing=true with id=%s, got existing=%v id=%s", req.ID, existing, dup.ID)
	}

	// Different thread may reuse the same client_request_id independently.
	otherReq, existing, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:        "t_2_bbbb2222",
		ClientRequestID: &cid,
		Label:           "Other Thread Secret",
		Reason:          "Independent thread",
		ExpiresAt:       reqExp,
	})
	if err != nil || existing || otherReq.ID == req.ID {
		t.Fatalf("other thread create: req=%+v existing=%v err=%v", otherReq, existing, err)
	}

	// Pending count check.
	n, err := db.CountPendingSecretRequests("t_1_aaaa1111")
	if err != nil || n != 1 {
		t.Fatalf("CountPendingSecretRequests = %d (%v), want 1", n, err)
	}

	// Submit transitions request -> submitted and creates available ref.
	refID, err := db.NextSecretRefID()
	if err != nil || !strings.HasPrefix(refID, "sref_1_") {
		t.Fatalf("NextSecretRefID = %q (%v)", refID, err)
	}
	subReq, ref, err := db.SubmitSecretRequest("t_1_aaaa1111", req.ID, refID, "secretref/"+refID, refExp, ts)
	if err != nil {
		t.Fatalf("SubmitSecretRequest: %v", err)
	}
	if subReq.Status != SecretRequestSubmitted || subReq.SecretRefID == nil || *subReq.SecretRefID != refID {
		t.Fatalf("submitted req mismatch: %+v", subReq)
	}
	if ref.State != SecretRefAvailable || ref.KeychainAccount != "secretref/"+refID {
		t.Fatalf("created ref mismatch: %+v", ref)
	}

	// Second submit on already-submitted request fails with Conflict.
	refID2, _ := db.NextSecretRefID()
	if _, _, err := db.SubmitSecretRequest("t_1_aaaa1111", req.ID, refID2, "secretref/"+refID2, refExp, ts); !errors.As(err, new(Conflict)) {
		t.Fatalf("expected Conflict on second submit, got %v", err)
	}

	// Cancel on already-submitted request fails with Conflict.
	if _, err := db.ResolveSecretRequest("t_1_aaaa1111", req.ID, SecretRequestCancelled, "late", ts); !errors.As(err, new(Conflict)) {
		t.Fatalf("expected Conflict on late cancel, got %v", err)
	}

	// Thread isolation: thread B cannot consume thread A's secretRef.
	if _, err := db.ConsumeSecretRef("t_2_bbbb2222", refID, "schedule_task:st_1", ts); !errors.As(err, new(Conflict)) {
		t.Fatalf("expected Conflict on wrong-thread consume, got %v", err)
	}

	// Consume succeeds once.
	consumed, err := db.ConsumeSecretRef("t_1_aaaa1111", refID, "schedule_task:st_1", ts)
	if err != nil {
		t.Fatalf("ConsumeSecretRef: %v", err)
	}
	if consumed.State != SecretRefConsumed || consumed.ConsumedBy == nil || *consumed.ConsumedBy != "schedule_task:st_1" {
		t.Fatalf("unexpected consumed ref: %+v", consumed)
	}

	// Second consume fails loudly with Conflict ("already consumed").
	if _, err := db.ConsumeSecretRef("t_1_aaaa1111", refID, "schedule_task:st_2", ts); !errors.As(err, new(Conflict)) || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("expected already-consumed Conflict, got %v", err)
	}
}

func TestSecretRefConcurrentConsumeRace(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	nowT := time.Now().UTC()
	ts := nowT.Format(time.RFC3339)
	exp := nowT.Add(15 * time.Minute).Format(time.RFC3339)

	req, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:  "t_race",
		Label:     "Race Secret",
		Reason:    "Concurrency test",
		ExpiresAt: exp,
		CreatedAt: ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}
	refID, err := db.NextSecretRefID()
	if err != nil {
		t.Fatalf("NextSecretRefID: %v", err)
	}
	if _, _, err := db.SubmitSecretRequest("t_race", req.ID, refID, "secretref/"+refID, exp, ts); err != nil {
		t.Fatalf("SubmitSecretRequest: %v", err)
	}

	const workers = 10
	var wins atomic.Int32
	var conflicts atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, err := db.ConsumeSecretRef("t_race", refID, "consumer", ts)
			if err == nil {
				wins.Add(1)
			} else if errors.As(err, new(Conflict)) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("wins=%d conflicts=%d, want 1 and %d", wins.Load(), conflicts.Load(), workers-1)
	}
}

func TestSecretRefExpiryAndRevoke(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()

	t0 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	ts0 := t0.Format(time.RFC3339)
	expPast := t0.Add(1 * time.Minute).Format(time.RFC3339)
	expFuture := t0.Add(30 * time.Minute).Format(time.RFC3339)
	tsLater := t0.Add(5 * time.Minute).Format(time.RFC3339)

	makeRef := func(threadID, exp string) SecretRef {
		req, _, err := db.CreateSecretRequest(SecretRequest{
			ThreadID:  threadID,
			Label:     "S",
			Reason:    "R",
			ExpiresAt: expFuture,
			CreatedAt: ts0,
		})
		if err != nil {
			t.Fatalf("CreateSecretRequest: %v", err)
		}
		refID, err := db.NextSecretRefID()
		if err != nil {
			t.Fatalf("NextSecretRefID: %v", err)
		}
		_, ref, err := db.SubmitSecretRequest(threadID, req.ID, refID, "secretref/"+refID, exp, ts0)
		if err != nil {
			t.Fatalf("SubmitSecretRequest: %v", err)
		}
		return ref
	}

	// 1. Lazy expiry on ConsumeSecretRef returns the row + Conflict.
	r1 := makeRef("t_exp", expPast)
	lazyRef, err := db.ConsumeSecretRef("t_exp", r1.ID, "consumer", tsLater)
	if !errors.As(err, new(Conflict)) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired Conflict, got %v", err)
	}
	if lazyRef.KeychainAccount != r1.KeychainAccount || lazyRef.State != SecretRefExpired {
		t.Fatalf("lazy expired ref mismatch: %+v", lazyRef)
	}

	// 2. Sweep expires stale refs only.
	r2 := makeRef("t_exp", expPast)
	r3 := makeRef("t_exp", expFuture)
	expired, err := db.ExpireStaleSecretRefs(tsLater)
	if err != nil {
		t.Fatalf("ExpireStaleSecretRefs: %v", err)
	}
	if len(expired) != 1 || expired[0].ID != r2.ID {
		t.Fatalf("expired = %+v, want only %s", expired, r2.ID)
	}

	// 3. Explicit single revoke.
	revoked, err := db.RevokeSecretRef("t_exp", r3.ID, tsLater)
	if err != nil || revoked.State != SecretRefRevoked {
		t.Fatalf("RevokeSecretRef: %+v (%v)", revoked, err)
	}
	if _, err := db.ConsumeSecretRef("t_exp", r3.ID, "consumer", tsLater); !errors.As(err, new(Conflict)) || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("expected revoked Conflict, got %v", err)
	}

	// 4. Bulk thread revoke (on archive/delete).
	r4 := makeRef("t_bulk", expFuture)
	r5 := makeRef("t_bulk", expFuture)
	bulk, err := db.RevokeAllThreadSecretRefs("t_bulk", tsLater)
	if err != nil || len(bulk) != 2 {
		t.Fatalf("RevokeAllThreadSecretRefs: len=%d err=%v", len(bulk), err)
	}
	for _, id := range []string{r4.ID, r5.ID} {
		got, ok := db.GetSecretRef(id)
		if !ok || got.State != SecretRefRevoked {
			t.Fatalf("ref %s after bulk revoke: ok=%v state=%s", id, ok, got.State)
		}
	}
}

func TestV8ToV9MigrationAndReopenSeqs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// Build a v8 database manually.
	if _, err := raw.Exec(schemaDDL); err != nil {
		t.Fatalf("schemaDDL: %v", err)
	}
	for _, m := range [][]string{v4Migration, v5Migration, v6Migration, v7Migration, v8Migration} {
		for _, stmt := range m {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("v8 stmt: %v", err)
			}
		}
	}
	if _, err := raw.Exec(`PRAGMA user_version = 8`); err != nil {
		t.Fatalf("set user_version=8: %v", err)
	}
	_ = raw.Close()

	db, err := New(path)
	if err != nil {
		t.Fatalf("New v8->v9: %v", err)
	}
	var v int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version = %d (%v), want %d", v, err, schemaVersion)
	}

	ts := time.Now().UTC().Format(time.RFC3339)
	exp := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	req, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:  "t_mig",
		Label:     "API Key",
		Reason:    "Migration check",
		ExpiresAt: exp,
		CreatedAt: ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}
	refID, err := db.NextSecretRefID()
	if err != nil {
		t.Fatalf("NextSecretRefID: %v", err)
	}
	if _, _, err := db.SubmitSecretRequest("t_mig", req.ID, refID, "secretref/"+refID, exp, ts); err != nil {
		t.Fatalf("SubmitSecretRequest: %v", err)
	}
	_ = db.Close()

	// Reopen and verify sequences continue past 1.
	db2, err := New(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()

	req2, _, err := db2.CreateSecretRequest(SecretRequest{
		ThreadID:  "t_mig",
		Label:     "API Key 2",
		Reason:    "Seq check",
		ExpiresAt: exp,
		CreatedAt: ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest 2: %v", err)
	}
	if !strings.HasPrefix(req2.ID, "sr_2_") {
		t.Fatalf("expected sr_2_* after reopen, got %s", req2.ID)
	}
	refID2, err := db2.NextSecretRefID()
	if err != nil || !strings.HasPrefix(refID2, "sref_2_") {
		t.Fatalf("expected sref_2_* after reopen, got %s (%v)", refID2, err)
	}
}

func TestSecretRefTurnLeaseLifecycle(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "turn-lease.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer db.Close()
	nowT := time.Now().UTC()
	ts := nowT.Format(time.RFC3339)
	exp := nowT.Add(15 * time.Minute).Format(time.RFC3339)

	sesA := "s_1_aaaa"
	sesB := "s_2_bbbb"

	// 1. Create a turn-scoped request bound to sesA.
	turnReq, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:   "t_1",
		SessionID:  &sesA,
		Label:      "Vault token",
		Reason:     "Rotate creds in Vault",
		ReuseScope: SecretReuseTurn,
		ExpiresAt:  exp,
		CreatedAt:  ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest(turn): %v", err)
	}
	if turnReq.ReuseScope != SecretReuseTurn {
		t.Fatalf("ReuseScope = %q, want %q", turnReq.ReuseScope, SecretReuseTurn)
	}
	turnRefID, err := db.NextSecretRefID()
	if err != nil {
		t.Fatalf("NextSecretRefID: %v", err)
	}
	_, turnRef, err := db.SubmitSecretRequest("t_1", turnReq.ID, turnRefID, "secretref/"+turnRefID, exp, ts)
	if err != nil {
		t.Fatalf("SubmitSecretRequest(turn): %v", err)
	}
	if turnRef.ReuseScope != SecretReuseTurn || turnRef.SessionID == nil || *turnRef.SessionID != sesA {
		t.Fatalf("turnRef = %+v, want reuse_scope=turn session_id=%s", turnRef, sesA)
	}

	// 2. Also create a default once-scoped request on the same session to verify isolation.
	onceReq, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:  "t_1",
		SessionID: &sesA,
		Label:     "One-time token",
		Reason:    "Single call",
		ExpiresAt: exp,
		CreatedAt: ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest(once): %v", err)
	}
	onceRefID, err := db.NextSecretRefID()
	if err != nil {
		t.Fatalf("NextSecretRefID: %v", err)
	}
	_, onceRef, err := db.SubmitSecretRequest("t_1", onceReq.ID, onceRefID, "secretref/"+onceRefID, exp, ts)
	if err != nil {
		t.Fatalf("SubmitSecretRequest(once): %v", err)
	}
	if onceRef.ReuseScope != SecretReuseOnce {
		t.Fatalf("onceRef.ReuseScope = %q, want once", onceRef.ReuseScope)
	}

	// 3. Turn-scoped ref can be used multiple times by sesA; burned=false and use_count increments.
	ref1, burned, err := db.UseSecretRefForTurn("t_1", sesA, turnRefID, "host_exec:1", ts)
	if err != nil || burned || ref1.UseCount != 1 || ref1.State != SecretRefAvailable {
		t.Fatalf("use 1 = (%+v, burned=%v, err=%v), want available use_count=1 burned=false", ref1, burned, err)
	}
	ref2, burned, err := db.UseSecretRefForTurn("t_1", sesA, turnRefID, "host_exec:2", ts)
	if err != nil || burned || ref2.UseCount != 2 || ref2.State != SecretRefAvailable {
		t.Fatalf("use 2 = (%+v, burned=%v, err=%v), want available use_count=2 burned=false", ref2, burned, err)
	}

	// 4. Different session or different thread is rejected.
	if _, _, err := db.UseSecretRefForTurn("t_1", sesB, turnRefID, "host_exec:other", ts); err == nil {
		t.Fatal("expected error using turn ref from another session")
	}
	if _, _, err := db.UseSecretRefForTurn("t_other", sesA, turnRefID, "host_exec:other", ts); err == nil {
		t.Fatal("expected error using turn ref from another thread")
	}

	// 5. RevokeSessionSecretRefs revokes sesA's turn ref, leaving onceRef available.
	revoked, err := db.RevokeSessionSecretRefs(sesA, ts)
	if err != nil {
		t.Fatalf("RevokeSessionSecretRefs: %v", err)
	}
	if len(revoked) != 1 || revoked[0].ID != turnRefID {
		t.Fatalf("revoked = %+v, want [%s]", revoked, turnRefID)
	}
	if _, _, err := db.UseSecretRefForTurn("t_1", sesA, turnRefID, "host_exec:3", ts); err == nil {
		t.Fatal("expected error after RevokeSessionSecretRefs")
	}

	// 6. Once-scoped ref is still available, and UseSecretRefForTurn burns it after 1 use.
	usedOnce, burned, err := db.UseSecretRefForTurn("t_1", sesA, onceRefID, "host_exec:once", ts)
	if err != nil || !burned || usedOnce.State != SecretRefConsumed || usedOnce.UseCount != 1 {
		t.Fatalf("once use = (%+v, burned=%v, err=%v), want consumed burned=true use_count=1", usedOnce, burned, err)
	}
	if _, _, err := db.UseSecretRefForTurn("t_1", sesA, onceRefID, "host_exec:once2", ts); err == nil {
		t.Fatal("expected error reusing burned once ref")
	}

	// 7. RevokeAllTurnSecretRefs revokes all available turn refs on startup recovery.
	turnReq2, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:   "t_1",
		SessionID:  &sesB,
		Label:      "Vault token 2",
		Reason:     "Crash test",
		ReuseScope: SecretReuseTurn,
		ExpiresAt:  exp,
		CreatedAt:  ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest(turn2): %v", err)
	}
	turnRefID2, _ := db.NextSecretRefID()
	if _, _, err := db.SubmitSecretRequest("t_1", turnReq2.ID, turnRefID2, "secretref/"+turnRefID2, exp, ts); err != nil {
		t.Fatalf("SubmitSecretRequest(turn2): %v", err)
	}
	allRevoked, err := db.RevokeAllTurnSecretRefs(ts)
	if err != nil {
		t.Fatalf("RevokeAllTurnSecretRefs: %v", err)
	}
	if len(allRevoked) != 1 || allRevoked[0].ID != turnRefID2 {
		t.Fatalf("allRevoked = %+v, want [%s]", allRevoked, turnRefID2)
	}
}

func TestV20SecretLeaseMigrationFromV19(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v19-to-v20.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	exp := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	req, _, err := db.CreateSecretRequest(SecretRequest{
		ThreadID:  "t_v19",
		Label:     "Pre-v20 secret",
		Reason:    "Migration check",
		ExpiresAt: exp,
		CreatedAt: ts,
	})
	if err != nil {
		t.Fatalf("CreateSecretRequest: %v", err)
	}
	refID, _ := db.NextSecretRefID()
	if _, _, err := db.SubmitSecretRequest("t_v19", req.ID, refID, "secretref/"+refID, exp, ts); err != nil {
		t.Fatalf("SubmitSecretRequest: %v", err)
	}
	// Simulate a v19 database by downgrading user_version and rebuilding tables without v20 columns.
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_secret_refs_session`,
		`CREATE TABLE secret_requests_v19 AS SELECT id, thread_id, session_id, client_request_id, label, reason, placeholder, status, secret_ref_id, cancel_reason, expires_at, created_at, resolved_at FROM secret_requests`,
		`DROP TABLE secret_requests`,
		`ALTER TABLE secret_requests_v19 RENAME TO secret_requests`,
		`CREATE TABLE secret_refs_v19 AS SELECT id, request_id, thread_id, label, keychain_account, state, consumed_by, expires_at, created_at, consumed_at FROM secret_refs`,
		`DROP TABLE secret_refs`,
		`ALTER TABLE secret_refs_v19 RENAME TO secret_refs`,
		`PRAGMA user_version = 19`,
	} {
		if _, err := db.db.Exec(stmt); err != nil {
			t.Fatalf("downgrade to v19 (%s): %v", stmt, err)
		}
	}
	_ = db.Close()

	migrated, err := New(path)
	if err != nil {
		t.Fatalf("migrate v19->v20: %v", err)
	}
	defer migrated.Close()

	gotReq, ok := migrated.GetSecretRequest("t_v19", req.ID)
	if !ok || gotReq.ReuseScope != SecretReuseOnce {
		t.Fatalf("migrated req = (%+v, ok=%v), want reuse_scope=once", gotReq, ok)
	}
	gotRef, ok := migrated.GetSecretRef(refID)
	if !ok || gotRef.ReuseScope != SecretReuseOnce || gotRef.UseCount != 0 || gotRef.SessionID != nil {
		t.Fatalf("migrated ref = (%+v, ok=%v), want reuse_scope=once use_count=0 session_id=nil", gotRef, ok)
	}
}
