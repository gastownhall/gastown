package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeRigMetadata(t *testing.T, town, rig, host string) {
	t.Helper()
	rigPath := filepath.Join(town, rig)
	canonical := filepath.Join(rigPath, "mayor", "rig", ".beads")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rigPath, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rigPath, ".beads", "redirect"), []byte("mayor/rig/.beads\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := `{"backend":"dolt","dolt_mode":"server","dolt_database":"project","dolt_server_host":"` + host + `"}`
	if err := os.WriteFile(filepath.Join(canonical, "metadata.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentEnvLetsBdFollowExternalRigBeads(t *testing.T) {
	t.Setenv("GT_DOLT_HOST", "127.0.0.1")
	t.Setenv("GT_DOLT_PORT", "3327")
	town := t.TempDir()
	writeRigMetadata(t, town, "shared", "beads.example.com")
	writeRigMetadata(t, town, "local", "127.0.0.1")

	external := AgentEnv(AgentEnvConfig{Role: "polecat", Rig: "shared", TownRoot: town})
	for _, key := range []string{"GT_DOLT_HOST", "GT_DOLT_PORT", "BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT"} {
		if value, ok := external[key]; !ok || value != "" {
			t.Fatalf("%s = %q (present %v), want cleared for an external rig", key, value, ok)
		}
	}

	local := AgentEnv(AgentEnvConfig{Role: "polecat", Rig: "local", TownRoot: town})
	if local["BEADS_DOLT_SERVER_HOST"] != "127.0.0.1" || local["BEADS_DOLT_SERVER_PORT"] != "3327" {
		t.Fatalf("local rig lost the town endpoint: host %q port %q", local["BEADS_DOLT_SERVER_HOST"], local["BEADS_DOLT_SERVER_PORT"])
	}
}
