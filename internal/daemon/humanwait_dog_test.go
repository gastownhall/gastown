package daemon

import (
	"io"
	"log"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/humanwait"
)

func TestHumanWaitDogInterval(t *testing.T) {
	cases := []struct {
		name    string
		config  *DaemonPatrolConfig
		want    time.Duration
	}{
		{"nil config", nil, defaultHumanWaitDogInterval},
		{"no patrols", &DaemonPatrolConfig{}, defaultHumanWaitDogInterval},
		{"no dog config", &DaemonPatrolConfig{Patrols: &PatrolsConfig{}}, defaultHumanWaitDogInterval},
		{"empty interval", &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{}}}, defaultHumanWaitDogInterval},
		{"custom interval", &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{IntervalStr: "15m"}}}, 15 * time.Minute},
		{"invalid interval falls back", &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{IntervalStr: "garbage"}}}, defaultHumanWaitDogInterval},
		{"zero interval falls back", &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{IntervalStr: "0s"}}}, defaultHumanWaitDogInterval},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := humanWaitDogInterval(tc.config); got != tc.want {
				t.Errorf("humanWaitDogInterval = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHumanWaitDogTopN(t *testing.T) {
	if got := humanWaitDogTopN(nil); got != humanwait.DefaultTopN {
		t.Errorf("default topN = %d, want %d", got, humanwait.DefaultTopN)
	}
	cfg := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{TopN: 25}}}
	if got := humanWaitDogTopN(cfg); got != 25 {
		t.Errorf("configured topN = %d, want 25", got)
	}
	// Zero/negative falls back to default (cap must never disable itself).
	cfg2 := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{TopN: 0}}}
	if got := humanWaitDogTopN(cfg2); got != humanwait.DefaultTopN {
		t.Errorf("zero topN = %d, want default %d", got, humanwait.DefaultTopN)
	}
}

func TestHumanWaitDogStaleAfter(t *testing.T) {
	if got := humanWaitDogStaleAfter(nil); got != humanwait.DefaultStaleAfter {
		t.Errorf("default staleAfter = %v, want %v", got, humanwait.DefaultStaleAfter)
	}
	cfg := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{StaleAfterStr: "24h"}}}
	if got := humanWaitDogStaleAfter(cfg); got != 24*time.Hour {
		t.Errorf("configured staleAfter = %v, want 24h", got)
	}
	// Invalid falls back to the 48h law-bearing default.
	cfg2 := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{StaleAfterStr: "-5h"}}}
	if got := humanWaitDogStaleAfter(cfg2); got != humanwait.DefaultStaleAfter {
		t.Errorf("negative staleAfter = %v, want default %v", got, humanwait.DefaultStaleAfter)
	}
}

func TestHumanWaitDog_PatrolOptIn(t *testing.T) {
	// The push-path dog is opt-in: code landing must NOT activate it
	// (ga-vvw no-install-without-coordination rule).
	if IsPatrolEnabled(nil, "human_wait_dog") {
		t.Error("nil config must leave human_wait_dog disabled")
	}
	if IsPatrolEnabled(&DaemonPatrolConfig{}, "human_wait_dog") {
		t.Error("empty config must leave human_wait_dog disabled")
	}
	enabled := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{Enabled: true}}}
	if !IsPatrolEnabled(enabled, "human_wait_dog") {
		t.Error("explicitly enabled human_wait_dog must be active")
	}
	disabled := &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{Enabled: false}}}
	if IsPatrolEnabled(disabled, "human_wait_dog") {
		t.Error("explicitly disabled human_wait_dog must be inactive")
	}
}

func TestRunHumanWaitDog_NoStores(t *testing.T) {
	// An empty town (no beads stores) must be a clean no-op, not a crash.
	d := &Daemon{
		config:        &Config{TownRoot: t.TempDir()},
		logger:        log.New(io.Discard, "", 0),
		patrolConfig:  &DaemonPatrolConfig{Patrols: &PatrolsConfig{HumanWaitDog: &HumanWaitDogConfig{Enabled: true}}},
		disabledPatrols: map[string]bool{},
	}
	d.runHumanWaitDog() // must not panic
}

func TestRunHumanWaitDog_PatrolInactive(t *testing.T) {
	// Inactive patrol: runHumanWaitDog returns without touching anything.
	d := &Daemon{
		config:         &Config{TownRoot: t.TempDir()},
		logger:         log.New(io.Discard, "", 0),
		patrolConfig:   nil, // opt-in dog inactive without config
		disabledPatrols: map[string]bool{},
	}
	d.runHumanWaitDog() // must not panic, must not write state
}
