package tmux

import (
	"reflect"
	"testing"
)

func TestWorkspaceTrustDialogKeys(t *testing.T) {
	cases := map[string]struct {
		content string
		want    []string
	}{
		"claude 2.1.332 pre-selects No, exit": {
			content: " Quick safety check: Is this a project you created or one you trust?\n ❯ No, exit\n   Yes, I trust this folder\n Enter to confirm · Esc to cancel",
			want:    []string{"Down", "Enter"},
		},
		"older claude pre-selects Yes": {
			content: " Quick safety check\n ❯ 1. Yes, I trust this folder\n   2. No, exit",
			want:    []string{"Enter"},
		},
		"codex trust and continue": {
			content: "  Trust this folder? Codex can read, edit, and run files here\n› 1. Trust and continue\n  2. Back to Agent Command Center",
			want:    []string{"Enter"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := workspaceTrustDialogKeys(tc.content); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("workspaceTrustDialogKeys() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestContainsWorkspaceTrustDialogCodexCapitalised(t *testing.T) {
	if !containsWorkspaceTrustDialog("  Trust this folder? Codex can read, edit, and run files here") {
		t.Fatal("Codex 'Trust this folder?' dialog not detected")
	}
}

func TestProjectMCPServerDialog(t *testing.T) {
	decline := "  New MCP server found in this project: example-server\n    Use this MCP server\n    Use this and all future MCP servers in this project\n  ❯ Continue without using this MCP server\n  Enter to confirm · Esc to reject"
	if !containsProjectMCPServerDialog(decline) || !projectMCPServerDialogDeclinePreselected(decline) {
		t.Fatal("decline-preselected MCP dialog not recognised")
	}
	enable := "  New MCP server found in this project: example-server\n  ❯ Use this MCP server\n    Continue without using this MCP server"
	if projectMCPServerDialogDeclinePreselected(enable) {
		t.Fatal("must not confirm when enabling is pre-selected")
	}
	if blocker, ok := containsBlockingStartupDialog(decline); !ok || blocker != "project MCP server prompt" {
		t.Fatalf("containsBlockingStartupDialog() = %q, %v", blocker, ok)
	}
}

func TestProjectMCPServerListDialog(t *testing.T) {
	list := "  3 new MCP servers found in this project\n  Select any you wish to enable.\n  ❯ [✔] example-server\n    [✔] GitHub\n       Enable selected\n Space to select · Esc to reject all"
	if !containsProjectMCPServerListDialog(list) || !containsProjectMCPServerDialog(list) {
		t.Fatal("multi-server MCP dialog not recognised")
	}
	if blocker, ok := containsBlockingStartupDialog(list); !ok || blocker != "project MCP server prompt" {
		t.Fatalf("containsBlockingStartupDialog() = %q, %v", blocker, ok)
	}
}
