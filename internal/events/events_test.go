package events

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateRecipient(t *testing.T) {
	tests := []struct {
		name      string
		recipient string
		wantErr   bool
	}{
		{name: "valid session name", recipient: "hq-dog-alpha"},
		{name: "valid with surrounding space", recipient: " hq-deacon "},
		{name: "empty", recipient: "", wantErr: true},
		{name: "whitespace only", recipient: "   ", wantErr: true},
		{name: "newline", recipient: "hq-dog\nalpha", wantErr: true},
		{name: "carriage return", recipient: "hq-dog\ralpha", wantErr: true},
		{name: "too long", recipient: strings.Repeat("x", maxRecipientLen+1), wantErr: true},
		{name: "exactly max length", recipient: strings.Repeat("x", maxRecipientLen)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRecipient(tt.recipient)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateRecipient(%q) error = %v, wantErr %v", tt.recipient, err, tt.wantErr)
			}
		})
	}
}

func TestRecipientMatches(t *testing.T) {
	tests := []struct {
		name           string
		eventRecipient string
		waiter         string
		want           bool
	}{
		{name: "exact match", eventRecipient: "hq-dog-alpha", waiter: "hq-dog-alpha", want: true},
		{name: "case-insensitive", eventRecipient: "HQ-DOG-ALPHA", waiter: "hq-dog-alpha", want: true},
		{name: "trim both sides", eventRecipient: " hq-dog-alpha ", waiter: " hq-dog-alpha ", want: true},
		{name: "different sessions", eventRecipient: "hq-deacon", waiter: "hq-dog-alpha", want: false},
		{name: "empty event recipient is broadcast (no match)", eventRecipient: "", waiter: "hq-dog-alpha", want: false},
		{name: "empty waiter never matches", eventRecipient: "hq-dog-alpha", waiter: "", want: false},
		{name: "both empty never matches", eventRecipient: "", waiter: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RecipientMatches(tt.eventRecipient, tt.waiter); got != tt.want {
				t.Errorf("RecipientMatches(%q, %q) = %v, want %v", tt.eventRecipient, tt.waiter, got, tt.want)
			}
		})
	}
}

func TestEventRecipientJSON(t *testing.T) {
	// Targeted event: recipient present on the wire.
	data, err := json.Marshal(Event{
		Timestamp: "2026-01-01T00:00:00Z",
		Type:      TypeNudge,
		Actor:     "deacon",
		Recipient: "hq-dog-alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"recipient":"hq-dog-alpha"`) {
		t.Errorf("targeted event missing recipient field: %s", data)
	}

	// Broadcast event: recipient omitted (wire-compatible with old readers).
	data, err = json.Marshal(Event{
		Timestamp: "2026-01-01T00:00:00Z",
		Type:      TypeSling,
		Actor:     "deacon",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "recipient") {
		t.Errorf("broadcast event should omit recipient field: %s", data)
	}

	// Legacy line (no recipient) unmarshals to empty recipient.
	var ev Event
	if err := json.Unmarshal([]byte(`{"ts":"2026-01-01","source":"gt","type":"sling","actor":"deacon","visibility":"feed"}`), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Recipient != "" {
		t.Errorf("legacy event recipient = %q, want empty", ev.Recipient)
	}
}

func TestLogTo_RejectsInvalidRecipient(t *testing.T) {
	// Validation happens before any file I/O, so this works outside a
	// workspace: an invalid recipient must error, never write.
	err := LogTo("", TypeNudge, "deacon", nil, VisibilityFeed)
	if err == nil {
		t.Error("LogTo with empty recipient: expected error")
	}
	if !strings.Contains(err.Error(), "invalid recipient") {
		t.Errorf("error should mention invalid recipient: %v", err)
	}

	err = LogFeedTo("hq-dog\nalpha", TypeNudge, "deacon", nil)
	if err == nil {
		t.Error("LogFeedTo with newline recipient: expected error")
	}
}

func TestLogTo_WritesRecipientOnWire(t *testing.T) {
	// Set up a throwaway workspace (mayor/town.json marker) so write()
	// resolves a town root and appends to .events.jsonl.
	townRoot := t.TempDir()
	mayorDir := filepath.Join(townRoot, "mayor")
	if err := os.MkdirAll(mayorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mayorDir, "town.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(townRoot)

	if err := LogFeedTo("hq-dog-alpha", TypeNudge, "deacon", MailPayload("deacon/dogs/alpha", "test")); err != nil {
		t.Fatalf("LogFeedTo: %v", err)
	}
	if err := LogFeed(TypeSling, "deacon", SlingPayload("hq-1", "mayor")); err != nil {
		t.Fatalf("LogFeed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(townRoot, EventsFile))
	if err != nil {
		t.Fatalf("reading events file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 event lines, got %d: %s", len(lines), data)
	}

	var targeted, broadcast Event
	if err := json.Unmarshal([]byte(lines[0]), &targeted); err != nil {
		t.Fatal(err)
	}
	if targeted.Recipient != "hq-dog-alpha" {
		t.Errorf("targeted event recipient = %q, want hq-dog-alpha", targeted.Recipient)
	}
	if !RecipientMatches(targeted.Recipient, "hq-dog-alpha") {
		t.Error("targeted event should match its recipient")
	}

	if err := json.Unmarshal([]byte(lines[1]), &broadcast); err != nil {
		t.Fatal(err)
	}
	if broadcast.Recipient != "" {
		t.Errorf("broadcast event recipient = %q, want empty", broadcast.Recipient)
	}
	if RecipientMatches(broadcast.Recipient, "hq-dog-alpha") {
		t.Error("broadcast event must not match any specific recipient")
	}
}

func TestSlingPayload(t *testing.T) {
	p := SlingPayload("gt-123", "gastown")
	if p["bead"] != "gt-123" {
		t.Errorf("bead = %v, want gt-123", p["bead"])
	}
	if p["target"] != "gastown" {
		t.Errorf("target = %v, want gastown", p["target"])
	}
}

func TestHookPayload(t *testing.T) {
	p := HookPayload("gt-456")
	if p["bead"] != "gt-456" {
		t.Errorf("bead = %v, want gt-456", p["bead"])
	}
	if len(p) != 1 {
		t.Errorf("expected 1 key, got %d", len(p))
	}
}

func TestUnhookPayload(t *testing.T) {
	p := UnhookPayload("gt-789")
	if p["bead"] != "gt-789" {
		t.Errorf("bead = %v, want gt-789", p["bead"])
	}
}

func TestHandoffPayload_WithSubject(t *testing.T) {
	p := HandoffPayload("working on auth", true)
	if p["to_session"] != true {
		t.Errorf("to_session = %v, want true", p["to_session"])
	}
	if p["subject"] != "working on auth" {
		t.Errorf("subject = %v, want 'working on auth'", p["subject"])
	}
}

func TestHandoffPayload_NoSubject(t *testing.T) {
	p := HandoffPayload("", false)
	if _, ok := p["subject"]; ok {
		t.Error("expected no subject key when empty")
	}
	if p["to_session"] != false {
		t.Errorf("to_session = %v, want false", p["to_session"])
	}
}

func TestDonePayload(t *testing.T) {
	p := DonePayload("gt-100", "polecat/alpha")
	if p["bead"] != "gt-100" {
		t.Errorf("bead = %v, want gt-100", p["bead"])
	}
	if p["branch"] != "polecat/alpha" {
		t.Errorf("branch = %v, want polecat/alpha", p["branch"])
	}
}

func TestMailPayload(t *testing.T) {
	p := MailPayload("mayor/", "status update")
	if p["to"] != "mayor/" {
		t.Errorf("to = %v, want mayor/", p["to"])
	}
	if p["subject"] != "status update" {
		t.Errorf("subject = %v, want 'status update'", p["subject"])
	}
}

func TestSpawnPayload(t *testing.T) {
	p := SpawnPayload("gastown", "alpha")
	if p["rig"] != "gastown" {
		t.Errorf("rig = %v, want gastown", p["rig"])
	}
	if p["polecat"] != "alpha" {
		t.Errorf("polecat = %v, want alpha", p["polecat"])
	}
}

func TestBootPayload(t *testing.T) {
	agents := []string{"witness", "refinery"}
	p := BootPayload("gastown", agents)
	if p["rig"] != "gastown" {
		t.Errorf("rig = %v, want gastown", p["rig"])
	}
	gotAgents, ok := p["agents"].([]string)
	if !ok {
		t.Fatal("agents is not []string")
	}
	if len(gotAgents) != 2 {
		t.Errorf("agents has %d items, want 2", len(gotAgents))
	}
}

func TestMergePayload_WithReason(t *testing.T) {
	p := MergePayload("mr-1", "alpha", "polecat/alpha", "conflict")
	if p["mr"] != "mr-1" {
		t.Errorf("mr = %v, want mr-1", p["mr"])
	}
	if p["reason"] != "conflict" {
		t.Errorf("reason = %v, want conflict", p["reason"])
	}
}

func TestMergePayload_NoReason(t *testing.T) {
	p := MergePayload("mr-2", "beta", "polecat/beta", "")
	if _, ok := p["reason"]; ok {
		t.Error("expected no reason key when empty")
	}
}

func TestPatrolPayload_WithMessage(t *testing.T) {
	p := PatrolPayload("gastown", 3, "all healthy")
	if p["rig"] != "gastown" {
		t.Errorf("rig = %v, want gastown", p["rig"])
	}
	if p["polecat_count"] != 3 {
		t.Errorf("polecat_count = %v, want 3", p["polecat_count"])
	}
	if p["message"] != "all healthy" {
		t.Errorf("message = %v, want 'all healthy'", p["message"])
	}
}

func TestPatrolPayload_NoMessage(t *testing.T) {
	p := PatrolPayload("gastown", 0, "")
	if _, ok := p["message"]; ok {
		t.Error("expected no message key when empty")
	}
}

func TestPolecatCheckPayload_WithIssue(t *testing.T) {
	p := PolecatCheckPayload("gastown", "alpha", "working", "gt-123")
	if p["issue"] != "gt-123" {
		t.Errorf("issue = %v, want gt-123", p["issue"])
	}
}

func TestPolecatCheckPayload_NoIssue(t *testing.T) {
	p := PolecatCheckPayload("gastown", "alpha", "working", "")
	if _, ok := p["issue"]; ok {
		t.Error("expected no issue key when empty")
	}
}

func TestNudgePayload(t *testing.T) {
	p := NudgePayload("gastown", "alpha", "stuck")
	if p["rig"] != "gastown" {
		t.Errorf("rig = %v, want gastown", p["rig"])
	}
	if p["target"] != "alpha" {
		t.Errorf("target = %v, want alpha", p["target"])
	}
	if p["reason"] != "stuck" {
		t.Errorf("reason = %v, want stuck", p["reason"])
	}
}

func TestEscalationPayload(t *testing.T) {
	p := EscalationPayload("gastown", "alpha", "mayor", "unresponsive")
	if p["to"] != "mayor" {
		t.Errorf("to = %v, want mayor", p["to"])
	}
	if p["reason"] != "unresponsive" {
		t.Errorf("reason = %v, want unresponsive", p["reason"])
	}
}

func TestKillPayload(t *testing.T) {
	p := KillPayload("gastown", "alpha", "zombie")
	if p["rig"] != "gastown" {
		t.Errorf("rig = %v, want gastown", p["rig"])
	}
	if p["target"] != "alpha" {
		t.Errorf("target = %v, want alpha", p["target"])
	}
	if p["reason"] != "zombie" {
		t.Errorf("reason = %v, want zombie", p["reason"])
	}
}

func TestHaltPayload(t *testing.T) {
	services := []string{"witness", "refinery", "deacon"}
	p := HaltPayload(services)
	gotServices, ok := p["services"].([]string)
	if !ok {
		t.Fatal("services is not []string")
	}
	if len(gotServices) != 3 {
		t.Errorf("services has %d items, want 3", len(gotServices))
	}
}

func TestSessionDeathPayload(t *testing.T) {
	p := SessionDeathPayload("gt-gastown-alpha", "gastown/polecats/alpha", "zombie cleanup", "daemon")
	if p["session"] != "gt-gastown-alpha" {
		t.Errorf("session = %v, want gt-gastown-alpha", p["session"])
	}
	if p["agent"] != "gastown/polecats/alpha" {
		t.Errorf("agent = %v", p["agent"])
	}
	if p["reason"] != "zombie cleanup" {
		t.Errorf("reason = %v", p["reason"])
	}
	if p["caller"] != "daemon" {
		t.Errorf("caller = %v", p["caller"])
	}
}

func TestMassDeathPayload_WithCause(t *testing.T) {
	sessions := []string{"s1", "s2"}
	p := MassDeathPayload(2, "5s", sessions, "rate limit")
	if p["count"] != 2 {
		t.Errorf("count = %v, want 2", p["count"])
	}
	if p["window"] != "5s" {
		t.Errorf("window = %v, want 5s", p["window"])
	}
	if p["possible_cause"] != "rate limit" {
		t.Errorf("possible_cause = %v, want 'rate limit'", p["possible_cause"])
	}
}

func TestMassDeathPayload_NoCause(t *testing.T) {
	p := MassDeathPayload(1, "3s", []string{"s1"}, "")
	if _, ok := p["possible_cause"]; ok {
		t.Error("expected no possible_cause key when empty")
	}
}

func TestSessionPayload_Full(t *testing.T) {
	p := SessionPayload("uuid-123", "gastown/crew/tester", "fixing bugs", "/some/dir")
	if p["session_id"] != "uuid-123" {
		t.Errorf("session_id = %v", p["session_id"])
	}
	if p["role"] != "gastown/crew/tester" {
		t.Errorf("role = %v", p["role"])
	}
	if p["topic"] != "fixing bugs" {
		t.Errorf("topic = %v", p["topic"])
	}
	if p["cwd"] != "/some/dir" {
		t.Errorf("cwd = %v", p["cwd"])
	}
}

func TestSessionPayload_Minimal(t *testing.T) {
	p := SessionPayload("uuid-456", "deacon", "", "")
	if _, ok := p["topic"]; ok {
		t.Error("expected no topic key when empty")
	}
	if _, ok := p["cwd"]; ok {
		t.Error("expected no cwd key when empty")
	}
}
