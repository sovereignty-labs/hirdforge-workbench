package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

// TestDecisionAutoReviewPassthrough pins the autoReview metadata contract
// (Wave 2A, Deliverable 3): a decision record's AutoReview is preserved
// through RegisterDecision / GetDecision / ListDecisions when present, and
// stays nil (and omitted from the wire) when absent — so rows without
// autoReview keep their identical JSON shape.
func TestDecisionAutoReviewPassthrough(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// --- with AutoReview: preserved end-to-end ------------------------------
	withAR := pendingDecision("t-ar", "s-ar")
	withAR.AutoReview = map[string]interface{}{
		"mode":       "auto-review",
		"confidence": 0.9,
		"notes":      []interface{}{"destructive", "outside-worktree"},
	}
	reg, err := db.RegisterDecision(withAR)
	if err != nil {
		t.Fatalf("register with auto_review: %v", err)
	}
	if !reflect.DeepEqual(reg.AutoReview, withAR.AutoReview) {
		t.Fatalf("RegisterDecision returned AutoReview = %v, want %+v", reg.AutoReview, withAR.AutoReview)
	}

	got, ok := db.GetDecision("t-ar", reg.ID)
	if !ok {
		t.Fatalf("GetDecision(%s) not found", reg.ID)
	}
	if !reflect.DeepEqual(got.AutoReview, withAR.AutoReview) {
		t.Fatalf("GetDecision AutoReview = %v, want %+v", got.AutoReview, withAR.AutoReview)
	}

	list := db.ListDecisions("t-ar")
	if len(list) != 1 {
		t.Fatalf("ListDecisions len = %d, want 1", len(list))
	}
	if !reflect.DeepEqual(list[0].AutoReview, withAR.AutoReview) {
		t.Fatalf("ListDecisions AutoReview = %v, want %+v", list[0].AutoReview, withAR.AutoReview)
	}
	// The wire carries it when present.
	raw, err := json.Marshal(list[0])
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	if _, ok := wire["auto_review"]; !ok {
		t.Fatalf("wire record missing auto_review when present: %s", raw)
	}

	// --- without AutoReview: nil and omitted ---------------------------------
	plain := pendingDecision("t-plain", "s-plain")
	reg2, err := db.RegisterDecision(plain)
	if err != nil {
		t.Fatalf("register plain: %v", err)
	}
	if reg2.AutoReview != nil {
		t.Fatalf("RegisterDecision AutoReview = %v, want nil", reg2.AutoReview)
	}
	got2, ok := db.GetDecision("t-plain", reg2.ID)
	if !ok {
		t.Fatalf("GetDecision(%s) not found", reg2.ID)
	}
	if got2.AutoReview != nil {
		t.Fatalf("GetDecision AutoReview = %v, want nil", got2.AutoReview)
	}
	list2 := db.ListDecisions("t-plain")
	if len(list2) != 1 {
		t.Fatalf("ListDecisions len = %d, want 1", len(list2))
	}
	if list2[0].AutoReview != nil {
		t.Fatalf("ListDecisions AutoReview = %v, want nil", list2[0].AutoReview)
	}
	raw2, err := json.Marshal(list2[0])
	if err != nil {
		t.Fatalf("marshal plain record: %v", err)
	}
	var wire2 map[string]json.RawMessage
	if err := json.Unmarshal(raw2, &wire2); err != nil {
		t.Fatalf("unmarshal plain wire: %v", err)
	}
	if _, ok := wire2["auto_review"]; ok {
		t.Fatalf("wire record carried auto_review when absent: %s", raw2)
	}
}

// TestStepJSONAutoReviewOmission pins the stored-column shape: the two-key
// JSON for rows without metadata, and the three-key extension with it.
func TestStepJSONAutoReviewOmission(t *testing.T) {
	plain, err := stepJSON("exec", map[string]interface{}{"command": "ls"}, nil)
	if err != nil {
		t.Fatalf("stepJSON(nil): %v", err)
	}
	if plain != `{"args":{"command":"ls"},"tool":"exec"}` {
		t.Fatalf("stepJSON(nil) = %s, want the identical two-key JSON", plain)
	}
	with, err := stepJSON("exec", map[string]interface{}{"command": "ls"},
		map[string]interface{}{"mode": "auto-review"})
	if err != nil {
		t.Fatalf("stepJSON(autoReview): %v", err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(with), &m); err != nil {
		t.Fatalf("unmarshal step JSON: %v", err)
	}
	ar, ok := m["auto_review"].(map[string]interface{})
	if !ok || ar["mode"] != "auto-review" {
		t.Fatalf("stepJSON(autoReview) = %s, want auto_review carried", with)
	}
}
