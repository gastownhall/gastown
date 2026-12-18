package beads

import (
	"strings"
	"testing"
)

func TestParseWakeFields_FullShape(t *testing.T) {
	desc := `dispatched_by: deacon
expected-action-by: 2026-12-17T23:00:00Z
wake-requested: 2026-12-17T23:00:00Z one-shot re-fire check
resumer-triple: (agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)
status-bead: ga-abc

some prose body here`
	f := ParseWakeFields(&Issue{Description: desc})
	if f == nil {
		t.Fatal("expected non-nil WakeFields")
	}
	if f.ExpectedActionBy != "2026-12-17T23:00:00Z" {
		t.Errorf("ExpectedActionBy = %q", f.ExpectedActionBy)
	}
	if !strings.HasPrefix(f.WakeRequested, "2026-12-17T23:00:00Z") {
		t.Errorf("WakeRequested = %q", f.WakeRequested)
	}
	if f.ResumerAgent != "deacon" {
		t.Errorf("ResumerAgent = %q", f.ResumerAgent)
	}
	if f.ResumerTime != "2026-12-17T23:00:00Z" {
		t.Errorf("ResumerTime = %q", f.ResumerTime)
	}
	if f.ResumerMechanism != "gt sling re-dispatch" {
		t.Errorf("ResumerMechanism = %q", f.ResumerMechanism)
	}
	if f.StatusBead != "ga-abc" {
		t.Errorf("StatusBead = %q", f.StatusBead)
	}
	if !f.IsDeadlineBearing() {
		t.Error("expected deadline-bearing")
	}
	if !f.HasResumerTriple() {
		t.Error("expected complete resumer triple")
	}
	if !f.CompletionContractComplete() {
		t.Error("expected complete completion contract")
	}
	if !f.HasPendingWake(false) {
		t.Error("wake-requested should count as pending wake")
	}
	if !f.HasPendingWake(false) || f.HasPendingWake(true) != true {
		t.Error("assignee form must count as pending wake")
	}
}

func TestParseWakeFields_UnderscoreVariants(t *testing.T) {
	desc := `expected_action_by: 2027-01-01T00:00:00Z
wake_requested: soon
resumer_triple: (agent=mayor, time=2027-01-01T00:00:00Z, mechanism=nudge)
status_bead: hq-xyz
wake_for: ga-123`
	f := ParseWakeFields(&Issue{Description: desc})
	if f == nil {
		t.Fatal("expected non-nil WakeFields")
	}
	if f.ExpectedActionBy == "" || f.WakeRequested == "" || f.StatusBead == "" || f.WakeFor != "ga-123" {
		t.Errorf("underscore variants not parsed: %+v", f)
	}
	if f.ResumerAgent != "mayor" || f.ResumerMechanism != "nudge" {
		t.Errorf("triple not parsed: %+v", f)
	}
}

func TestParseWakeFields_None(t *testing.T) {
	if f := ParseWakeFields(&Issue{Description: "just prose\nno fields"}); f != nil {
		t.Errorf("expected nil, got %+v", f)
	}
	if f := ParseWakeFields(&Issue{Description: ""}); f != nil {
		t.Errorf("expected nil for empty description")
	}
	if f := ParseWakeFields(nil); f != nil {
		t.Errorf("expected nil for nil issue")
	}
}

func TestParseWakeFields_NullValueTolerated(t *testing.T) {
	desc := "wake-requested: null\nexpected-action-by: 2026-12-01T00:00:00Z"
	f := ParseWakeFields(&Issue{Description: desc})
	if f == nil {
		t.Fatal("expected non-nil (deadline marker present)")
	}
	if f.WakeRequested != "" {
		t.Errorf("null value should be ignored, got %q", f.WakeRequested)
	}
}

func TestParseResumerTriple_Malformed(t *testing.T) {
	// Missing parens + partial components
	agent, tm, mech := ParseResumerTriple("agent=deacon, time=2026-12-17T23:00:00Z")
	if agent != "deacon" || tm != "2026-12-17T23:00:00Z" || mech != "" {
		t.Errorf("got (%q,%q,%q)", agent, tm, mech)
	}
	agent, tm, mech = ParseResumerTriple("garbage")
	if agent != "" || tm != "" || mech != "" {
		t.Errorf("garbage should yield empty components, got (%q,%q,%q)", agent, tm, mech)
	}
}

func TestFormatResumerTriple_Shape(t *testing.T) {
	got := FormatResumerTriple("deacon", "2026-12-17T23:00:00Z", "gt sling re-dispatch")
	want := "(agent=deacon, time=2026-12-17T23:00:00Z, mechanism=gt sling re-dispatch)"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
	// Round-trip
	a, tm, m := ParseResumerTriple(got)
	if a != "deacon" || tm != "2026-12-17T23:00:00Z" || m != "gt sling re-dispatch" {
		t.Errorf("round-trip failed: (%q,%q,%q)", a, tm, m)
	}
}

func TestCompletionContractComplete_Partial(t *testing.T) {
	base := &WakeFields{
		ExpectedActionBy: "2026-12-17T23:00:00Z",
		WakeRequested:    "2026-12-17T23:00:00Z",
		StatusBead:       "ga-st-base",
		ResumerAgent:     "deacon",
		ResumerTime:      "2026-12-17T23:00:00Z",
		ResumerMechanism: "gt sling re-dispatch",
	}
	if !base.CompletionContractComplete() {
		t.Error("full set should be complete")
	}
	noStatus := *base
	noStatus.StatusBead = ""
	if noStatus.CompletionContractComplete() {
		t.Error("missing status bead should be incomplete")
	}
	noTriple := *base
	noTriple.ResumerMechanism = ""
	noTriple.StatusBead = "ga-x"
	if noTriple.CompletionContractComplete() {
		t.Error("missing triple component should be incomplete")
	}
}

func TestSetWakeFields_ReplacesPreserves(t *testing.T) {
	issue := &Issue{
		Description: "dispatched_by: deacon\nexpected-action-by: 2026-12-17T23:00:00Z\nwake-requested: old\n\nbody prose line\nmore body",
	}
	newDesc := SetWakeFields(issue, &WakeFields{
		ExpectedActionBy: "2026-12-17T23:00:00Z",
		WakeRequested:    "2026-12-18T00:00:00Z",
		ResumerAgent:     "deacon",
		ResumerTime:      "2026-12-18T00:00:00Z",
		ResumerMechanism: "gt sling re-dispatch",
		StatusBead:       "ga-status",
	})
	// Old wake-requested replaced, not duplicated
	if strings.Count(newDesc, "wake-requested:") != 1 {
		t.Errorf("wake-requested should appear exactly once:\n%s", newDesc)
	}
	if strings.Contains(newDesc, "old") {
		t.Errorf("old value should be gone:\n%s", newDesc)
	}
	// Non-wake content preserved
	if !strings.Contains(newDesc, "dispatched_by: deacon") {
		t.Errorf("dispatched_by preserved:\n%s", newDesc)
	}
	if !strings.Contains(newDesc, "body prose line") || !strings.Contains(newDesc, "more body") {
		t.Errorf("prose preserved:\n%s", newDesc)
	}
	// Re-parsing the result yields the new fields
	f := parseWakeFieldsFromDescription(newDesc)
	if f == nil || !f.CompletionContractComplete() {
		t.Errorf("re-parse incomplete: %+v", f)
	}
}

func TestSetWakeFields_NilIssue(t *testing.T) {
	got := SetWakeFields(nil, &WakeFields{WakeFor: "ga-1"})
	if got != "wake-for: ga-1" {
		t.Errorf("got %q", got)
	}
}

func TestIsLiveWakeStatus(t *testing.T) {
	live := []string{"open", "in_progress", "hooked", "blocked"}
	dead := []string{"closed", "deferred", "tombstone", "pinned", ""}
	for _, s := range live {
		if !IsLiveWakeStatus(s) {
			t.Errorf("%q should be live", s)
		}
	}
	for _, s := range dead {
		if IsLiveWakeStatus(s) {
			t.Errorf("%q should not be live", s)
		}
	}
}

func TestHasPendingWake_NilReceiver(t *testing.T) {
	var f *WakeFields
	if !f.HasPendingWake(true) {
		t.Error("nil fields + assignee should be pending wake")
	}
	if f.HasPendingWake(false) {
		t.Error("nil fields + no assignee should not be pending wake")
	}
	if f.IsDeadlineBearing() {
		t.Error("nil fields not deadline-bearing")
	}
}