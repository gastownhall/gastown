package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// installFakeBdForDogDone puts a fake bd on PATH. The dog has one hooked
// formula wisp (with two open steps) and one hooked bead that is not a formula
// run. Like real bd 1.3.4, `list --parent` does not return wisp children; only
// `show --children` does. Returns the path of the log of close commands.
func installFakeBdForDogDone(t *testing.T, hooked string) (closeLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix shell script mock")
	}
	binDir := t.TempDir()
	closeLog = filepath.Join(t.TempDir(), "close.log")
	hookedFile := filepath.Join(t.TempDir(), "hooked.json")
	if err := os.WriteFile(hookedFile, []byte(hooked), 0o644); err != nil {
		t.Fatalf("write hooked json: %v", err)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" show "*--children*)
    printf '{"hq-wisp-root":[{"id":"hq-wisp-report","status":"open"},{"id":"hq-wisp-scan","status":"closed"},{"id":"hq-wisp-reap","status":"open"}],"schema_version":1}\n'
    ;;
  *" query "*) cat %q ;;
  *" close "*) echo "$*" >> %q ;;
  *" list "*) echo '[]' ;;
esac
`, hookedFile, closeLog)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return closeLog
}

func TestCloseDogMoleculesClosesOpenStepsThenRoot(t *testing.T) {
	closeLog := installFakeBdForDogDone(t, `[
		{"id":"hq-wisp-root","status":"hooked","description":"attached_formula: mol-dog-reaper"},
		{"id":"hq-wisp-realwork","status":"hooked","description":"a hooked bead that is not a formula run"}
	]`)

	closed, err := closeDogMolecules(t.TempDir(), "alpha")
	if err != nil {
		t.Fatalf("closeDogMolecules: %v", err)
	}
	if closed != 1 {
		t.Errorf("closed molecules = %d, want 1", closed)
	}

	data, err := os.ReadFile(closeLog)
	if err != nil {
		t.Fatalf("nothing was closed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want a steps close then a root close, got %q", lines)
	}
	for _, line := range lines {
		if !strings.Contains(line, "--force") {
			t.Errorf("close without --force leaves blocked steps open: %q", line)
		}
	}
	for _, id := range []string{"hq-wisp-report", "hq-wisp-reap"} {
		if !strings.Contains(lines[0], id) {
			t.Errorf("open step %s not closed first: %q", id, lines[0])
		}
	}
	if strings.Contains(lines[0], "hq-wisp-scan") {
		t.Errorf("already-closed step closed again: %q", lines[0])
	}
	if !strings.Contains(lines[1], "hq-wisp-root") {
		t.Errorf("root not closed last: %q", lines[1])
	}
	if strings.Contains(string(data), "hq-wisp-realwork") {
		t.Errorf("closed a hooked bead that is not a formula run: %q", data)
	}
}

func TestCloseDogMoleculesWithNothingHooked(t *testing.T) {
	closeLog := installFakeBdForDogDone(t, `[]`)

	closed, err := closeDogMolecules(t.TempDir(), "alpha")
	if err != nil {
		t.Fatalf("closeDogMolecules: %v", err)
	}
	if closed != 0 {
		t.Errorf("closed molecules = %d, want 0", closed)
	}
	if data, err := os.ReadFile(closeLog); err == nil {
		t.Errorf("unexpected close: %q", data)
	}
}
