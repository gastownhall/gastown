package tmux

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStatusLineDisabled(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(root, ".runtime", "status-line.off")

	cases := []struct {
		name string
		env  string
		root string
		flag bool
		want bool
	}{
		{"default is on", "", root, false, false},
		{"env off", "off", root, false, true},
		{"env false", "FALSE", root, false, true},
		{"env on stays on", "on", root, false, false},
		{"flag file", "", root, true, true},
		{"flag file without town root", "", "", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GT_STATUS_LINE", c.env)
			t.Setenv("GT_TOWN_ROOT", c.root)
			_ = os.Remove(flag)
			if c.flag {
				if err := os.WriteFile(flag, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := StatusLineDisabled(); got != c.want {
				t.Fatalf("StatusLineDisabled() = %v, want %v", got, c.want)
			}
		})
	}
}
