package session

import "testing"

// TestLookupRig verifies the known/unknown distinction that PrefixForRig's
// DefaultPrefix fallback hides (hq-drek).
func TestLookupRig(t *testing.T) {
	reg := NewPrefixRegistry()
	reg.Register("ga", "game")
	reg.Register("gt", "gastown")

	if prefix, ok := reg.LookupRig("game"); !ok || prefix != "ga" {
		t.Errorf("LookupRig(game) = %q, %v; want ga, true", prefix, ok)
	}
	if prefix, ok := reg.LookupRig("unknown-rig"); ok || prefix != "" {
		t.Errorf("LookupRig(unknown) = %q, %v; want \"\", false", prefix, ok)
	}
	// PrefixForRig still falls back to DefaultPrefix for unknown rigs.
	if got := reg.PrefixForRig("unknown-rig"); got != DefaultPrefix {
		t.Errorf("PrefixForRig(unknown) = %q, want %q", got, DefaultPrefix)
	}
}

// TestRefinerySessionForRig pins the hq-afj9 "never guess" rule: a registered
// rig resolves to its refinery session; an unregistered rig yields "" so
// producers fall back to broadcast instead of a guessed DefaultPrefix name.
func TestRefinerySessionForRig(t *testing.T) {
	old := DefaultRegistry()
	reg := NewPrefixRegistry()
	reg.Register("ga", "game")
	SetDefaultRegistry(reg)
	defer func() { SetDefaultRegistry(old) }()

	if got := RefinerySessionForRig("game"); got != "ga-refinery" {
		t.Errorf("RefinerySessionForRig(game) = %q, want ga-refinery", got)
	}
	if got := RefinerySessionForRig("nonexistent"); got != "" {
		t.Errorf("RefinerySessionForRig(nonexistent) = %q, want \"\" (broadcast, never guess)", got)
	}
	if got := RefinerySessionForRig(""); got != "" {
		t.Errorf("RefinerySessionForRig(\"\") = %q, want \"\"", got)
	}
}

func TestWitnessSessionForRig(t *testing.T) {
	old := DefaultRegistry()
	reg := NewPrefixRegistry()
	reg.Register("ga", "game")
	SetDefaultRegistry(reg)
	defer func() { SetDefaultRegistry(old) }()

	if got := WitnessSessionForRig("game"); got != "ga-witness" {
		t.Errorf("WitnessSessionForRig(game) = %q, want ga-witness", got)
	}
	if got := WitnessSessionForRig("nonexistent"); got != "" {
		t.Errorf("WitnessSessionForRig(nonexistent) = %q, want \"\" (broadcast, never guess)", got)
	}
}
