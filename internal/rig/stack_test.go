package rig

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/git"
)

func writeStackMarkers(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func addStackRig(t *testing.T, sparse []string, markers ...string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-based bd shim not reliable on Windows CI")
	}
	fakeBDForAddRig(t)
	repo := createTestGitRepoForRig(t, "project")
	writeStackMarkers(t, repo, markers...)
	g := git.NewGit(repo)
	if err := g.Add("."); err != nil {
		t.Fatal(err)
	}
	if err := g.Commit("Add project markers"); err != nil {
		t.Fatal(err)
	}

	root, rigs := setupTestTown(t)
	mgr := NewManager(root, rigs, git.NewGit(root))
	added, err := mgr.AddRig(AddRigOptions{
		Name: "project", GitURL: repo, SkipDoltCheck: true, SparseCheckout: sparse,
	})
	if err != nil {
		t.Fatal(err)
	}
	return config.RigSettingsPath(added.Path)
}

func TestAddRig_DetectsCommands(t *testing.T) {
	path := addStackRig(t, nil, "go.mod", "frontend/package.json", "frontend/pnpm-lock.yaml")
	settings, err := config.LoadRigSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Namepool != nil {
		t.Error("AddRig should leave namepool assignment to the CLI")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Queue    map[string]string `json:"merge_queue"`
		Detected map[string]string `json:"detected_commands"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || len(raw.Queue) != 3 {
		t.Fatalf("expected only three commands in merge_queue, got %s", data)
	}
	if !maps.Equal(raw.Detected, raw.Queue) {
		t.Fatalf("missing original command defaults: %s", data)
	}
	mq := settings.MergeQueue
	if mq == nil || mq.TestCommand != "go test ./... && (cd ./frontend && pnpm test)" ||
		mq.LintCommand != "golangci-lint run ./... && (cd ./frontend && pnpm run lint)" ||
		mq.BuildCommand != "go build ./... && (cd ./frontend && pnpm run build)" {
		t.Fatalf("unexpected merge queue commands: %+v", mq)
	}
}

func TestAddRig_PreservesRepoSettings(t *testing.T) {
	path := addStackRig(t, []string{"app"}, "app/package.json", config.RepoSettingsPath)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("generated local overrides for a repo with settings: %v", err)
	}
}

func TestGenerateRigSettings(t *testing.T) {
	for _, tc := range []struct {
		name              string
		files             []string
		test, lint, build string
	}{
		{"npm", []string{"package.json"}, "npm test", "npm run lint", "npm run build"},
		{"yarn", []string{"package.json", "yarn.lock"}, "yarn test", "yarn run lint", "yarn run build"},
		{"bun", []string{"package.json", "bun.lockb"}, "bun run test", "bun run lint", "bun run build"},
		{"bun text lock", []string{"package.json", "bun.lock"}, "bun run test", "bun run lint", "bun run build"},
		{"requirements", []string{"requirements.txt"}, "pytest", "ruff check .", "python -m build"},
		{"setup", []string{"setup.py"}, "pytest", "ruff check .", "python -m build"},
		{"python", []string{"pyproject.toml", "requirements.txt", "setup.py"}, "pytest", "ruff check .", "python -m build"},
		{"rust and ruby", []string{"Cargo.toml", "Gemfile"},
			"cargo test && bundle exec rspec", "cargo clippy && bundle exec rubocop", "cargo build && bundle exec rake build"},
		{"shared and local locks", []string{"yarn.lock", "b/package.json", "b/package-lock.json", "a/package.json"},
			"(cd ./a && yarn test) && (cd ./b && npm test)",
			"(cd ./a && yarn run lint) && (cd ./b && npm run lint)",
			"(cd ./a && yarn run build) && (cd ./b && npm run build)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rigPath, repo := t.TempDir(), t.TempDir()
			path := config.RigSettingsPath(rigPath)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			writeStackMarkers(t, repo, tc.files...)
			if err := generateRigSettings(rigPath, repo); err != nil {
				t.Fatal(err)
			}
			settings, err := config.LoadRigSettings(path)
			if err != nil {
				t.Fatal(err)
			}
			mq := settings.MergeQueue
			if mq == nil || mq.TestCommand != tc.test || mq.LintCommand != tc.lint || mq.BuildCommand != tc.build {
				t.Fatalf("unexpected merge queue commands: %+v", mq)
			}
		})
	}
}

func TestGenerateRigSettings_SkipsUnrecognizedAndUnsafeMarkers(t *testing.T) {
	rigPath, repo := t.TempDir(), t.TempDir()
	writeStackMarkers(t, repo, "README.md", "a/b/go.mod", "bad;name/package.json", "Gemfile/README")
	if runtime.GOOS != "windows" {
		if err := os.Symlink("README.md", filepath.Join(repo, "Cargo.toml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("a/b", filepath.Join(repo, "linked")); err != nil {
			t.Fatal(err)
		}
	}
	if err := generateRigSettings(rigPath, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config.RigSettingsPath(rigPath)); !os.IsNotExist(err) {
		t.Fatalf("unexpected local settings: %v", err)
	}
}

func TestGenerateRigSettings_PreservesLocalSettings(t *testing.T) {
	rigPath, repo := t.TempDir(), t.TempDir()
	writeStackMarkers(t, repo, "go.mod")
	path := config.RigSettingsPath(rigPath)
	settings := config.NewRigSettings()
	settings.MergeQueue.TestCommand = "make check"
	if err := config.SaveRigSettings(path, settings); err != nil {
		t.Fatal(err)
	}
	if err := generateRigSettings(rigPath, repo); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadRigSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.MergeQueue == nil || got.MergeQueue.TestCommand != "make check" || got.Namepool == nil {
		t.Fatalf("changed existing settings: %+v", got)
	}
}
