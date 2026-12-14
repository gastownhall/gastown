package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/scheduler/capacity"
)

func TestShouldFireCrossRigEscalation_Debounces(t *testing.T) {
	resetCrossRigEscalationStateForTest()
	t.Cleanup(resetCrossRigEscalationStateForTest)

	now := time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC)
	if !shouldFireCrossRigEscalation("walletui", "hq", now) {
		t.Fatalf("first call must fire")
	}
	// Second call inside the debounce window must NOT fire.
	if shouldFireCrossRigEscalation("walletui", "hq", now.Add(30*time.Minute)) {
		t.Fatalf("second call inside debounce window must not fire")
	}
	// After the debounce window elapses, fire again.
	if !shouldFireCrossRigEscalation("walletui", "hq", now.Add(crossRigEscalationDebounce+time.Minute)) {
		t.Fatalf("call past debounce window must fire")
	}
}

func TestShouldFireCrossRigEscalation_KeyedByRigAndPrefix(t *testing.T) {
	resetCrossRigEscalationStateForTest()
	t.Cleanup(resetCrossRigEscalationStateForTest)

	now := time.Date(2026, 4, 30, 12, 0, 0, 0, time.UTC)

	if !shouldFireCrossRigEscalation("walletui", "hq", now) {
		t.Fatalf("walletui/hq first call must fire")
	}
	// Different rig — should fire independently.
	if !shouldFireCrossRigEscalation("furiosa", "hq", now) {
		t.Fatalf("furiosa/hq must fire (different rig)")
	}
	// Different prefix on same rig — should fire independently.
	if !shouldFireCrossRigEscalation("walletui", "wisp", now) {
		t.Fatalf("walletui/wisp must fire (different prefix)")
	}
	// Same (rig, prefix) repeats — debounced.
	if shouldFireCrossRigEscalation("walletui", "hq", now.Add(time.Minute)) {
		t.Fatalf("walletui/hq repeat must not fire")
	}
}

func TestDispatchSingleBeadRawReviewOnlyHookFailureClearsMetadata(t *testing.T) {
	townRoot, _, descPath := setupMutableBDRawSlingTest(t, "Keep this body.")

	prevSpawn := spawnPolecatForSling
	prevHook := hookBeadWithRetryWithTownRootFn
	t.Cleanup(func() {
		spawnPolecatForSling = prevSpawn
		hookBeadWithRetryWithTownRootFn = prevHook
	})
	spawnPolecatForSling = func(rigName string, opts SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
		return &SpawnedPolecatInfo{
			RigName:     rigName,
			PolecatName: "toast",
			ClonePath:   filepath.Join(townRoot, "gastown", "polecats", "toast"),
		}, nil
	}
	hookBeadWithRetryWithTownRootFn = func(beadID, targetAgent, hookDir, townRoot string) error {
		assertHasRawReviewMetadata(t, readMutableBDDescription(t, descPath))
		return errors.New("forced hook failure")
	}

	_, err := dispatchSingleBead(capacity.PendingBead{
		ID:         "gt-context",
		WorkBeadID: "gt-rawrollback",
		TargetRig:  "gastown",
		Context: &capacity.SlingContextFields{
			WorkBeadID:  "gt-rawrollback",
			TargetRig:   "gastown",
			HookRawBead: true,
			NoMerge:     true,
			ReviewOnly:  true,
		},
	}, townRoot, "test")
	if err == nil {
		t.Fatal("expected scheduler dispatch hook failure")
	}
	assertNoRawReviewMetadata(t, readMutableBDDescription(t, descPath))
}

func TestListBlockedWorkBeadIDStatesPartialFailureFailsClosedPerGroup(t *testing.T) {
	townRoot := t.TempDir()
	townBeadsDir := filepath.Join(townRoot, ".beads")
	if err := os.MkdirAll(townBeadsDir, 0o755); err != nil {
		t.Fatalf("mkdir town beads: %v", err)
	}
	routes := []beads.Route{
		{Prefix: "a-", Path: "rig-a"},
		{Prefix: "b-", Path: "rig-b"},
	}
	if err := beads.WriteRoutes(townBeadsDir, routes); err != nil {
		t.Fatalf("write routes: %v", err)
	}

	blocked, unknown, err := listBlockedWorkBeadIDStatesWithRunner(townRoot, []string{"a-ready", "b-ready", "b-other"}, func(beadsDir string, groupedIDs []string) ([]byte, error) {
		switch groupedIDs[0][:1] {
		case "a":
			return []byte(`[{"id":"a-ready"}]`), nil
		case "b":
			return nil, fmt.Errorf("blocked query failed")
		default:
			return nil, fmt.Errorf("unexpected group %s", beadsDir)
		}
	})
	if err != nil {
		t.Fatalf("partial blocked query failure returned error: %v", err)
	}
	if !blocked["a-ready"] {
		t.Fatalf("a-ready should be marked blocked from successful group")
	}
	if unknown["a-ready"] {
		t.Fatalf("a-ready should not be blocked-unknown")
	}
	if !unknown["b-ready"] || !unknown["b-other"] {
		t.Fatalf("failed group IDs should be blocked-unknown, got %#v", unknown)
	}

	_, unknown, err = listBlockedWorkBeadIDStatesWithRunner(townRoot, []string{"a-ready", "b-ready"}, func(string, []string) ([]byte, error) {
		return []byte(`not-json`), nil
	})
	if err == nil {
		t.Fatalf("all blocked query JSON failures should return an error")
	}
	if !unknown["a-ready"] || !unknown["b-ready"] {
		t.Fatalf("all failed groups should mark every ID blocked-unknown, got %#v", unknown)
	}
}

func TestIsScheduledWorkBeadReadyFailsClosedForBlockedUnknown(t *testing.T) {
	info := beadStatusInfo{Status: "open"}
	if isScheduledWorkBeadReady("gt-ready", info, true, nil, map[string]bool{"gt-ready": true}) {
		t.Fatalf("blocked-unknown source must not be scheduler-ready")
	}
}

func TestCapacityStarvationAlarmWorthy(t *testing.T) {
	ready := []capacity.PendingBead{
		{ID: "ctx-1", WorkBeadID: "gt-work-1", TargetRig: "gastown"},
		{ID: "ctx-2", WorkBeadID: "gt-work-2", TargetRig: "game"},
	}
	base := func(cap polecatCapacitySnapshot) *schedulerDispatchPlan {
		return &schedulerDispatchPlan{
			State:       &capacity.SchedulerState{},
			MaxPolecats: 1,
			Capacity:    cap,
			Ready:       ready,
		}
	}

	tests := []struct {
		name string
		plan *schedulerDispatchPlan
		want bool
	}{
		{
			name: "phantom occupancy alarms (hq-gs3g class: 0 free, no live session, no MR, no reservation)",
			plan: base(polecatCapacitySnapshot{Max: 1, Working: 1, Free: 0}),
			want: true,
		},
		{
			name: "recovery-blocked occupancy with no live session alarms",
			plan: base(polecatCapacitySnapshot{Max: 1, RecoveryBlocked: 1, Free: 0}),
			want: true,
		},
		{
			name: "live session explains occupancy — ready beads waiting is normal",
			plan: base(polecatCapacitySnapshot{Max: 1, Working: 1, ActiveSessions: 1, Free: 0}),
			want: false,
		},
		{
			name: "pending MR explains occupancy — capacity legitimately held",
			plan: base(polecatCapacitySnapshot{Max: 1, PendingMR: 1, Free: 0}),
			want: false,
		},
		{
			name: "in-flight reservation explains occupancy — mid-admission",
			plan: base(polecatCapacitySnapshot{Max: 1, Reservations: 1, Free: 0}),
			want: false,
		},
		{
			name: "free capacity — no starvation",
			plan: base(polecatCapacitySnapshot{Max: 1, Free: 1}),
			want: false,
		},
		{
			name: "no ready beads — nothing to starve",
			plan: &schedulerDispatchPlan{
				State:       &capacity.SchedulerState{},
				MaxPolecats: 1,
				Capacity:    polecatCapacitySnapshot{Max: 1, Working: 1, Free: 0},
			},
			want: false,
		},
		{
			name: "paused scheduler — skip",
			plan: func() *schedulerDispatchPlan {
				p := base(polecatCapacitySnapshot{Max: 1, Working: 1, Free: 0})
				p.State.Paused = true
				p.State.PausedBy = "mayor"
				return p
			}(),
			want: false,
		},
		{
			name: "direct mode (max_polecats<=0) — skip",
			plan: func() *schedulerDispatchPlan {
				p := base(polecatCapacitySnapshot{Max: 0, Working: 1, Free: 0})
				p.MaxPolecats = 0
				return p
			}(),
			want: false,
		},
		{
			name: "only messaging-labeled beads ready — not dispatchable work, no alarm",
			plan: &schedulerDispatchPlan{
				State:       &capacity.SchedulerState{},
				MaxPolecats: 1,
				Capacity:    polecatCapacitySnapshot{Max: 1, Working: 1, Free: 0},
				Ready: []capacity.PendingBead{
					{ID: "ctx-msg", WorkBeadID: "gt-msg-1", Labels: []string{capacity.LabelMessage}},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := capacityStarvationAlarmWorthy(tt.plan); got != tt.want {
				t.Fatalf("capacityStarvationAlarmWorthy() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShouldFireCapacityStarvationEscalation_Debounces(t *testing.T) {
	resetCapacityStarvationStateForTest()
	t.Cleanup(resetCapacityStarvationStateForTest)

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if !shouldFireCapacityStarvationEscalation(now) {
		t.Fatalf("first call must fire")
	}
	if shouldFireCapacityStarvationEscalation(now.Add(30 * time.Minute)) {
		t.Fatalf("second call inside debounce window must not fire")
	}
	if !shouldFireCapacityStarvationEscalation(now.Add(capacityStarvationDebounce + time.Minute)) {
		t.Fatalf("call past debounce window must fire")
	}
}
