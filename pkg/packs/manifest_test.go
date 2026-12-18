package packs

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSquadRoleMaxRoundsParsing verifies the optional max_rounds field parses
// (and is omitted when zero) — the JSON shape the manifest decoder accepts.
func TestSquadRoleMaxRoundsParsing(t *testing.T) {
	const raw = `{"schema_version":1,"id":"pack","name":"P","version":"1.0.0","squad_roles":[{"id":"role","name":"R","role":"qb","max_rounds":300}]}`
	m, err := ParseManifest([]byte(raw))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if len(m.SquadRoles) != 1 || m.SquadRoles[0].MaxRounds != 300 {
		t.Fatalf("parsed squad roles = %+v, want MaxRounds 300", m.SquadRoles)
	}
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("valid max_rounds=300 rejected: %v", err)
	}

	// Zero (unset) is valid and omitted on the wire.
	m2 := validManifest()
	m2.SquadRoles = []SquadRolePreset{{ID: "qb", Name: "QB", Role: "qb"}}
	if err := ValidateManifest(m2); err != nil {
		t.Fatalf("unset max_rounds rejected: %v", err)
	}
	b, err := json.Marshal(m2)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out, err := ParseManifest(b)
	if err != nil {
		t.Fatalf("round-trip parse: %v", err)
	}
	if out.SquadRoles[0].MaxRounds != 0 {
		t.Fatalf("unset max_rounds = %d, want 0", out.SquadRoles[0].MaxRounds)
	}
}

// TestValidateManifest_SquadRoleMaxRoundsBounds verifies the validation
// bounds: 0 (unset) is always fine; a non-zero value must be within
// [SquadMaxRoundsMin, SquadMaxRoundsMax].
func TestValidateManifest_SquadRoleMaxRoundsBounds(t *testing.T) {
	with := func(n int) Manifest {
		m := validManifest()
		m.SquadRoles = []SquadRolePreset{{ID: "qb", Name: "QB", Role: "qb", MaxRounds: n}}
		return m
	}
	valid := []int{0, SquadMaxRoundsMin, 200, SquadMaxRoundsMax}
	for _, n := range valid {
		if err := ValidateManifest(with(n)); err != nil {
			t.Fatalf("max_rounds=%d: valid role rejected: %v", n, err)
		}
	}
	invalid := []int{-1, 1, SquadMaxRoundsMin - 1, SquadMaxRoundsMax + 1, 1000}
	for _, n := range invalid {
		err := ValidateManifest(with(n))
		if err == nil || !strings.Contains(err.Error(), "max_rounds") {
			t.Fatalf("max_rounds=%d: want a loud max_rounds error, got %v", n, err)
		}
	}
}
