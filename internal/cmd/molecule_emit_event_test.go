package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/channelevents"
)

func TestEmitEvent(t *testing.T) {
	t.Run("basic event creation", func(t *testing.T) {
		townRoot := t.TempDir()

		path, err := channelevents.EmitToTown(townRoot, "test-channel", "MERGE_READY", []string{"polecat=nux", "branch=feat/test"})
		if err != nil {
			t.Fatalf("EmitEvent failed: %v", err)
		}
		if !strings.HasSuffix(path, ".event") {
			t.Errorf("expected .event suffix, got %q", path)
		}

		// Read and verify content
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("failed to read event file: %v", err)
		}

		var event map[string]interface{}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("failed to parse event JSON: %v", err)
		}
		if event["type"] != "MERGE_READY" {
			t.Errorf("type = %v, want MERGE_READY", event["type"])
		}
		if event["channel"] != "test-channel" {
			t.Errorf("channel = %v, want test-channel", event["channel"])
		}
		if event["timestamp"] == nil {
			t.Error("expected timestamp to be set")
		}

		payload, ok := event["payload"].(map[string]interface{})
		if !ok {
			t.Fatalf("payload is not a map: %T", event["payload"])
		}
		if payload["polecat"] != "nux" {
			t.Errorf("payload.polecat = %v, want nux", payload["polecat"])
		}
		if payload["branch"] != "feat/test" {
			t.Errorf("payload.branch = %v, want feat/test", payload["branch"])
		}
	})

	t.Run("empty payload", func(t *testing.T) {
		townRoot := t.TempDir()
		path, err := channelevents.EmitToTown(townRoot, "test-channel", "PATROL_WAKE", nil)
		if err != nil {
			t.Fatalf("EmitEvent failed: %v", err)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("failed to read event file: %v", err)
		}

		var event map[string]interface{}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("failed to parse event JSON: %v", err)
		}
		if event["type"] != "PATROL_WAKE" {
			t.Errorf("type = %v, want PATROL_WAKE", event["type"])
		}

		payload, ok := event["payload"].(map[string]interface{})
		if !ok {
			t.Fatalf("payload is not a map: %T", event["payload"])
		}
		if len(payload) != 0 {
			t.Errorf("expected empty payload, got %v", payload)
		}
	})

	t.Run("multiple events unique paths", func(t *testing.T) {
		townRoot := t.TempDir()
		paths := make(map[string]bool)
		for i := 0; i < 5; i++ {
			path, err := channelevents.EmitToTown(townRoot, "test-channel", "TEST", nil)
			if err != nil {
				t.Fatalf("EmitEvent failed on iteration %d: %v", i, err)
			}
			if paths[path] {
				t.Errorf("duplicate path on iteration %d: %s", i, path)
			}
			paths[path] = true
		}
	})

	t.Run("malformed payload pair ignored", func(t *testing.T) {
		townRoot := t.TempDir()
		path, err := channelevents.EmitToTown(townRoot, "test-channel", "TEST", []string{"valid=yes", "no-equals-sign"})
		if err != nil {
			t.Fatalf("EmitEvent failed: %v", err)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("failed to read event file: %v", err)
		}

		var event map[string]interface{}
		json.Unmarshal(data, &event)
		payload := event["payload"].(map[string]interface{})
		if payload["valid"] != "yes" {
			t.Errorf("expected payload.valid=yes, got %v", payload["valid"])
		}
		// "no-equals-sign" has no = so strings.Cut returns found=false, skipped
		if _, exists := payload["no-equals-sign"]; exists {
			t.Error("malformed pair should not be in payload")
		}
	})
}

func TestEmitEventChannelValidation(t *testing.T) {
	townRoot := t.TempDir()

	// Valid channel name should succeed
	_, err := channelevents.EmitToTown(townRoot, "valid-channel", "TEST", nil)
	if err != nil {
		t.Errorf("valid channel name rejected: %v", err)
	}

	// Path traversal should be rejected
	_, err = channelevents.EmitToTown(townRoot, "../etc", "TEST", nil)
	if err == nil {
		t.Error("expected error for path traversal channel name, got nil")
	}

	// Slash in channel should be rejected
	_, err = channelevents.EmitToTown(townRoot, "foo/bar", "TEST", nil)
	if err == nil {
		t.Error("expected error for channel with slash, got nil")
	}

	// Empty channel should be rejected
	_, err = channelevents.EmitToTown(townRoot, "", "TEST", nil)
	if err == nil {
		t.Error("expected error for empty channel name, got nil")
	}
}

func TestEmitEventPIDInFilename(t *testing.T) {
	townRoot := t.TempDir()
	path, err := channelevents.EmitToTown(townRoot, "test-channel", "TEST", nil)
	if err != nil {
		t.Fatalf("emit failed: %v", err)
	}

	// Filename should contain PID for uniqueness: <nanoseconds>-<seq>-<pid>.event
	base := filepath.Base(path)
	if !strings.Contains(base, "-") {
		t.Errorf("filename %q should contain separator '-'", base)
	}
	parts := strings.Split(strings.TrimSuffix(base, ".event"), "-")
	if len(parts) != 3 {
		t.Errorf("filename %q should be <nanos>-<seq>-<pid>.event, got %d parts", base, len(parts))
	}
}

func TestEmitEventResult(t *testing.T) {
	result := EmitEventResult{
		Path:    "/home/gt/events/refinery/12345.event",
		Channel: "refinery",
		Type:    "MERGE_READY",
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	var decoded EmitEventResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	if decoded.Path != result.Path {
		t.Errorf("path = %q, want %q", decoded.Path, result.Path)
	}
	if decoded.Channel != result.Channel {
		t.Errorf("channel = %q, want %q", decoded.Channel, result.Channel)
	}
	if decoded.Type != result.Type {
		t.Errorf("type = %q, want %q", decoded.Type, result.Type)
	}
}

// TestRunMoleculeEmitEventRecipient pins the hq-drek --recipient flag: the
// emitted event file carries the addressed session, and the default stays a
// wire-compatible broadcast (no recipient field).
func TestRunMoleculeEmitEventRecipient(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "mayor"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	oldChannel := emitEventChannel
	oldType := emitEventType
	oldPayload := emitEventPayload
	oldRecipient := emitEventRecipient
	oldJSON := moleculeJSON
	t.Cleanup(func() {
		emitEventChannel = oldChannel
		emitEventType = oldType
		emitEventPayload = oldPayload
		emitEventRecipient = oldRecipient
		moleculeJSON = oldJSON
	})

	emitEventChannel = "refinery"
	emitEventType = "PATROL_WAKE"
	emitEventPayload = []string{"source=witness"}
	moleculeJSON = false

	// Addressed emit.
	emitEventRecipient = "ga-refinery"
	if err := runMoleculeEmitEvent(nil, nil); err != nil {
		t.Fatalf("addressed emit failed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "events", "refinery"))
	if err != nil {
		t.Fatalf("reading event dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 event file, got %d", len(entries))
	}
	data, err := os.ReadFile(filepath.Join(root, "events", "refinery", entries[0].Name()))
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}
	var event map[string]interface{}
	if err := json.Unmarshal(data, &event); err != nil {
		t.Fatalf("parsing event: %v", err)
	}
	if event["recipient"] != "ga-refinery" {
		t.Errorf("recipient = %v, want ga-refinery", event["recipient"])
	}

	// Default (empty) emit stays broadcast.
	emitEventRecipient = ""
	if err := runMoleculeEmitEvent(nil, nil); err != nil {
		t.Fatalf("broadcast emit failed: %v", err)
	}
	entries, err = os.ReadDir(filepath.Join(root, "events", "refinery"))
	if err != nil {
		t.Fatalf("reading event dir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 event files, got %d", len(entries))
	}
	// Filenames are nanosecond-timestamp ordered: entries[1] is the newest
	// (broadcast) emit; entries[0] is the addressed one verified above.
	data, err = os.ReadFile(filepath.Join(root, "events", "refinery", entries[1].Name()))
	if err != nil {
		t.Fatalf("reading event file: %v", err)
	}
	if strings.Contains(string(data), `"recipient"`) {
		t.Errorf("default emit must stay broadcast (no recipient field): %s", data)
	}

	// Invalid recipient is rejected before writing.
	emitEventRecipient = "bad\nrecipient"
	if err := runMoleculeEmitEvent(nil, nil); err == nil {
		t.Error("expected error for newline-bearing recipient, got nil")
	}
}
