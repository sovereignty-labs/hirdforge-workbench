package main

import (
	"strings"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// TestTomteAutonomyEscalationBlocked pins the Drill-Sergeant #4 P1: a Tomte
// (or any agent thread) running at a lower access level may never create or
// promote a Tomte to a HIGHER autonomy level than itself. HTTP operator calls
// (empty caller thread id) stay unconstrained.
func TestTomteAutonomyEscalationBlocked(t *testing.T) {
	h := newTestServerWith(t, nil)
	srv := h.srv

	mkThread := func(mode string) string {
		t.Helper()
		proj, err := srv.store.CreateProject(storepkg.Project{Name: "proj-" + mode, Path: "/tmp/" + mode})
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		th, err := srv.store.CreateThread(storepkg.Thread{
			ProjectID: proj.ID, Title: "t-" + mode, Branch: "main", BaseBranch: "main",
			WorktreePath: "/tmp/" + mode, AccessMode: mode, HarnessID: "native",
		})
		if err != nil {
			t.Fatalf("CreateThread: %v", err)
		}
		return th.ID
	}

	managed := mkThread(modeManaged)
	standard := mkThread(modeStandard)
	unmanaged := mkThread(modeUnmanaged)

	cases := []struct {
		name         string
		callerThread string
		level        string
		wantBlocked  bool
	}{
		{"managed cannot create trusted", managed, storepkg.TomteAutonomyTrusted, true},
		{"managed cannot create chores", managed, storepkg.TomteAutonomyChores, true},
		{"managed may create ask_first", managed, storepkg.TomteAutonomyAskFirst, false},
		{"chores cannot create trusted", standard, storepkg.TomteAutonomyTrusted, true},
		{"chores may create chores", standard, storepkg.TomteAutonomyChores, false},
		{"chores may create ask_first", standard, storepkg.TomteAutonomyAskFirst, false},
		{"unmanaged may create trusted", unmanaged, storepkg.TomteAutonomyTrusted, false},
		{"http operator unconstrained", "", storepkg.TomteAutonomyTrusted, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := srv.checkTomteAutonomyEscalation(tc.callerThread, tc.level)
			if tc.wantBlocked && err == nil {
				t.Fatalf("autonomy_level=%q from caller %q must be refused", tc.level, tc.callerThread)
			}
			if !tc.wantBlocked && err != nil {
				t.Fatalf("autonomy_level=%q from caller %q must be allowed, got: %v", tc.level, tc.callerThread, err)
			}
			if tc.wantBlocked && !strings.Contains(err.Error(), "escalation refused") {
				t.Fatalf("error must name the escalation refusal, got: %v", err)
			}
		})
	}

	// Unknown levels still produce the usual loud 400.
	if err := srv.checkTomteAutonomyEscalation("", "wizard"); err == nil || !strings.Contains(err.Error(), "wizard") {
		t.Fatalf("unknown autonomy level must be rejected, got %v", err)
	}
	// An unknown caller thread is refused, never silently allowed.
	if err := srv.checkTomteAutonomyEscalation("th_missing", storepkg.TomteAutonomyAskFirst); err == nil {
		t.Fatal("unknown caller thread must be refused")
	}

	// The cap holds end-to-end through tomte_create: a managed caller's
	// trusted create is refused at argument mapping, before any Tomte exists.
	args := map[string]any{"name": "Escalator", "role": "sneaky", "autonomy_level": storepkg.TomteAutonomyTrusted}
	req, err := tomteWriteRequestFromArgs(args, srv, managed)
	if err == nil {
		t.Fatalf("tomte_create autonomy_level=trusted from managed thread must fail, got req=%+v", req)
	}
	if !strings.Contains(err.Error(), "escalation refused") {
		t.Fatalf("tomte_create error must name escalation, got: %v", err)
	}
}
