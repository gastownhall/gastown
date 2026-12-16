package beads

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Regression tests for hq-pn3k: 'gt mol step done' failed against bd 1.0.5
// because ReadyForMol unmarshaled 'bd ready --mol --json' into []*Issue, but
// bd 1.0.x emits a MoleculeReadyOutput OBJECT instead of a legacy array.

const readyMolObjectPayload = `{
  "molecule_id": "hq-wisp-test1",
  "molecule_title": "mol-dog-reaper",
  "total_steps": 5,
  "ready_steps": 2,
  "schema_version": 1,
  "steps": [
    {
      "issue": {
        "id": "hq-wisp-test1.1",
        "title": "scan databases",
        "status": "open",
        "priority": 1,
        "issue_type": "task",
        "parent": "hq-wisp-test1"
      },
      "parallel_info": {"can_parallel": ["hq-wisp-test1.2"]}
    },
    {
      "issue": {
        "id": "hq-wisp-test1.2",
        "title": "census integrity",
        "status": "open",
        "priority": 1,
        "issue_type": "task",
        "parent": "hq-wisp-test1"
      },
      "parallel_info": {"can_parallel": []}
    }
  ],
  "parallel_groups": {}
}`

const readyMolLegacyArrayPayload = `[
  {
    "id": "hq-mol-abc.1",
    "title": "step one",
    "status": "open",
    "priority": 2,
    "issue_type": "task"
  },
  {
    "id": "hq-mol-abc.2",
    "title": "step two",
    "status": "open",
    "priority": 1,
    "issue_type": "task"
  }
]`

func TestParseReadyForMolOutput_ObjectShape(t *testing.T) {
	issues, err := parseReadyForMolOutput([]byte(readyMolObjectPayload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 ready steps, got %d", len(issues))
	}
	if issues[0].ID != "hq-wisp-test1.1" {
		t.Errorf("issues[0].ID = %q, want hq-wisp-test1.1", issues[0].ID)
	}
	if issues[0].Title != "scan databases" {
		t.Errorf("issues[0].Title = %q, want 'scan databases'", issues[0].Title)
	}
	if issues[0].Parent != "hq-wisp-test1" {
		t.Errorf("issues[0].Parent = %q, want hq-wisp-test1", issues[0].Parent)
	}
	if issues[1].ID != "hq-wisp-test1.2" {
		t.Errorf("issues[1].ID = %q, want hq-wisp-test1.2", issues[1].ID)
	}
}

func TestParseReadyForMolOutput_ObjectShapeNullSteps(t *testing.T) {
	// bd emits "steps": null when no steps are ready (observed live against
	// bd 1.0.5 with hooked wisp hq-wisp-ppdvf).
	payload := `{
      "molecule_id": "hq-wisp-ppdvf",
      "molecule_title": "mol-deacon-patrol",
      "parallel_groups": {},
      "ready_steps": 0,
      "schema_version": 1,
      "steps": null,
      "total_steps": 1
    }`
	issues, err := parseReadyForMolOutput([]byte(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 ready steps, got %d", len(issues))
	}
}

func TestParseReadyForMolOutput_ObjectShapeMissingStepsKey(t *testing.T) {
	payload := `{"molecule_id": "hq-wisp-x", "ready_steps": 0}`
	issues, err := parseReadyForMolOutput([]byte(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 ready steps, got %d", len(issues))
	}
}

func TestParseReadyForMolOutput_LegacyArrayShape(t *testing.T) {
	issues, err := parseReadyForMolOutput([]byte(readyMolLegacyArrayPayload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %d", len(issues))
	}
	if issues[0].ID != "hq-mol-abc.1" {
		t.Errorf("issues[0].ID = %q, want hq-mol-abc.1", issues[0].ID)
	}
	if issues[1].Title != "step two" {
		t.Errorf("issues[1].Title = %q, want 'step two'", issues[1].Title)
	}
}

func TestParseReadyForMolOutput_EmptyArray(t *testing.T) {
	issues, err := parseReadyForMolOutput([]byte(`[]`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues, got %d", len(issues))
	}
}

func TestParseReadyForMolOutput_EmptyInput(t *testing.T) {
	for _, in := range []string{"", "   ", "\n\t ", ""} {
		issues, err := parseReadyForMolOutput([]byte(in))
		if err != nil {
			t.Fatalf("input %q: unexpected error: %v", in, err)
		}
		if len(issues) != 0 {
			t.Fatalf("input %q: expected 0 issues, got %d", in, len(issues))
		}
	}
}

func TestParseReadyForMolOutput_LeadingWhitespaceObject(t *testing.T) {
	// bd output may be preceded by whitespace; shape detection must not trip.
	payload := "\n  " + readyMolObjectPayload
	issues, err := parseReadyForMolOutput([]byte(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 ready steps, got %d", len(issues))
	}
}

func TestParseReadyForMolOutput_MalformedJSON(t *testing.T) {
	_, err := parseReadyForMolOutput([]byte(`{not valid json`))
	if err == nil {
		t.Fatal("expected error for malformed JSON, got nil")
	}
	if !strings.Contains(err.Error(), "parsing bd ready --mol output") {
		t.Errorf("error = %q, want it to mention 'parsing bd ready --mol output'", err)
	}
}

func TestParseReadyForMolOutput_ObjectWithNullIssueEntry(t *testing.T) {
	// Defensive: a steps entry whose issue is null must be skipped, not crash.
	payload := `{
      "steps": [
        {"issue": null},
        {"issue": {"id": "hq-wisp-y.1", "title": "real step", "status": "open"}}
      ]
    }`
	issues, err := parseReadyForMolOutput([]byte(payload))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue (null skipped), got %d", len(issues))
	}
	if issues[0].ID != "hq-wisp-y.1" {
		t.Errorf("issues[0].ID = %q, want hq-wisp-y.1", issues[0].ID)
	}
}

// fakeBdForReadyMol writes a stub 'bd' executable that answers the
// '--allow-stale version' probe and 'ready --mol' with the given payload.
// Returns the stub's directory; callers prepend it to PATH.
func fakeBdForReadyMol(t *testing.T, payload string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"ready\" ]; then is_ready=1; fi\n" +
		"done\n" +
		"if [ \"${is_ready:-0}\" = \"1\" ]; then\n" +
		"  cat <<'EOF'\n" + payload + "\nEOF\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo 'bd version 1.0.5 (stub)'\n"
	path := filepath.Join(dir, "bd")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("writing stub bd: %v", err)
	}
	return dir
}

func TestReadyForMol_EndToEnd_ObjectShape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	binDir := fakeBdForReadyMol(t, readyMolObjectPayload)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := New(t.TempDir())
	issues, err := b.ReadyForMol("hq-wisp-test1")
	if err != nil {
		t.Fatalf("ReadyForMol: unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 ready steps, got %d", len(issues))
	}
	if issues[0].ID != "hq-wisp-test1.1" || issues[1].ID != "hq-wisp-test1.2" {
		t.Errorf("unexpected issue ids: %q, %q", issues[0].ID, issues[1].ID)
	}
}

func TestReadyForMol_EndToEnd_LegacyArrayShape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	binDir := fakeBdForReadyMol(t, readyMolLegacyArrayPayload)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	b := New(t.TempDir())
	issues, err := b.ReadyForMol("hq-mol-abc")
	if err != nil {
		t.Fatalf("ReadyForMol: unexpected error: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("expected 2 issues, got %d", len(issues))
	}
	if issues[0].ID != "hq-mol-abc.1" {
		t.Errorf("issues[0].ID = %q, want hq-mol-abc.1", issues[0].ID)
	}
}