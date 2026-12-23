package rig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/steveyegge/gastown/internal/config"
)

// Subdirectory names become part of shell commands. Only use simple, visible
// directory names and never follow symlinks or read scripts from manifests.
var stackDirName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

type stackCommands struct {
	tests, lints, builds []string
}

// collect adds each stack once per directory and returns the package manager
// for child packages that share the root lockfile.
func (c *stackCommands) collect(dir string, entries []os.DirEntry, manager string) string {
	files := make(map[string]bool)
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			files[entry.Name()] = true
		}
	}
	switch {
	case files["package-lock.json"]:
		manager = "npm"
	case files["pnpm-lock.yaml"]:
		manager = "pnpm"
	case files["yarn.lock"]:
		manager = "yarn"
	case files["bun.lock"] || files["bun.lockb"]:
		manager = "bun"
	}

	inDir := func(cmd string) string {
		if dir == "" {
			return cmd
		}
		return "(cd ./" + dir + " && " + cmd + ")"
	}
	add := func(test, lint, build string) {
		c.tests = append(c.tests, inDir(test))
		c.lints = append(c.lints, inDir(lint))
		c.builds = append(c.builds, inDir(build))
	}
	if files["go.mod"] {
		add("go test ./...", "golangci-lint run ./...", "go build ./...")
	}
	if files["package.json"] {
		test := manager + " test"
		if manager == "bun" {
			test = "bun run test" // bun test invokes the built-in runner.
		}
		add(test, manager+" run lint", manager+" run build")
	}
	if files["Cargo.toml"] {
		add("cargo test", "cargo clippy", "cargo build")
	}
	if files["pyproject.toml"] || files["setup.py"] || files["requirements.txt"] {
		add("pytest", "ruff check .", "python -m build")
	}
	if files["Gemfile"] {
		add("bundle exec rspec", "bundle exec rubocop", "bundle exec rake build")
	}
	return manager
}

func generateRigSettings(rigPath, repoRoot string) error {
	path := config.RigSettingsPath(rigPath)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return err
	}
	entries, err := os.ReadDir(repoRoot)
	if err != nil {
		return err
	}
	var commands stackCommands
	manager := commands.collect("", entries, "npm")
	for _, entry := range entries {
		if !entry.IsDir() || !stackDirName.MatchString(entry.Name()) {
			continue
		}
		children, err := os.ReadDir(filepath.Join(repoRoot, entry.Name()))
		if err != nil {
			return err
		}
		commands.collect(entry.Name(), children, manager)
	}
	if len(commands.tests) == 0 {
		return nil
	}

	// A full MergeQueueConfig would also serialize unrelated policy settings.
	defaults := map[string]string{
		"test_command":  strings.Join(commands.tests, " && "),
		"lint_command":  strings.Join(commands.lints, " && "),
		"build_command": strings.Join(commands.builds, " && "),
	}
	settings := map[string]any{
		"type":              "rig-settings",
		"version":           config.CurrentRigSettingsVersion,
		"merge_queue":       defaults,
		"detected_commands": defaults,
	}

	// Don't overwrite settings created while scanning the clone.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(settings); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}
