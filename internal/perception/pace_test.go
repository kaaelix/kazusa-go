package perception

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestSlowedUntilParity(t *testing.T) {
	cfg := DefaultSimulationSettings() // 6h, 90m, 10m
	t0 := int64(1_700_000_000_000)

	// Fresh or recently heard from player (< 6h) => full pace.
	if _, slowed := SlowedUntil(PaceRecord{}, cfg, false, 0, t0); slowed {
		t.Fatal("expected unset playerAt to run at full pace")
	}
	if _, slowed := SlowedUntil(PaceRecord{PlayerAt: t0, TurnAt: t0}, cfg, false, 0, t0+5*3_600_000); slowed {
		t.Fatal("expected < 6h since player to run at full pace")
	}

	// Past 6h since player => slowed to TurnAt + 90m.
	now := t0 + 7*3_600_000
	turnAt := now - 20*60_000
	nb, slowed := SlowedUntil(PaceRecord{PlayerAt: t0, TurnAt: turnAt}, cfg, false, 0, now)
	if !slowed || nb != turnAt+90*60_000 {
		t.Fatalf("expected slowed until %d, got slowed=%v nb=%d", turnAt+90*60_000, slowed, nb)
	}

	// Sleeping extends slowedUntil to taskEndMS when later than TurnAt+90m.
	wakeAt := now + 4*3_600_000
	nbSleep, slowed := SlowedUntil(PaceRecord{PlayerAt: t0, TurnAt: turnAt}, cfg, true, wakeAt, now)
	if !slowed || nbSleep != wakeAt {
		t.Fatalf("expected sleeping slowed until %d, got slowed=%v nb=%d", wakeAt, slowed, nbSleep)
	}

	// "never" disables slowing completely.
	neverCfg := cfg
	neverCfg.SlowAfterHours = "never"
	if _, slowed := SlowedUntil(PaceRecord{PlayerAt: t0, TurnAt: turnAt}, neverCfg, false, 0, now); slowed {
		t.Fatal("expected slowAfterHours=never to keep full pace")
	}
}

func TestSimulationSettingsStorePersistAndValidate(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "sim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ss := NewSimulationSettingsStore(st)
	if eff := ss.Effective(); eff.SlowTurnMinutes != 90 || eff.MinActivityMinutes != 10 {
		t.Fatalf("unexpected defaults: %+v", eff)
	}
	turnMin := 120
	minAct := 15.0
	resp, err := ss.Save(SimulationOverrides{
		SlowAfterHours:     "never",
		SlowTurnMinutes:    &turnMin,
		MinActivityMinutes: &minAct,
	})
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if resp.Effective.SlowAfterHours != "never" || resp.Effective.SlowTurnMinutes != 120 || resp.Effective.MinActivityMinutes != 15 {
		t.Fatalf("unexpected saved effective: %+v", resp.Effective)
	}

	reloaded := NewSimulationSettingsStore(st)
	if eff := reloaded.Effective(); eff.SlowAfterHours != "never" || eff.SlowTurnMinutes != 120 || eff.MinActivityMinutes != 15 {
		t.Fatalf("expected persisted overrides after reload, got %+v", eff)
	}

	bad := 5
	if _, err := ss.Save(SimulationOverrides{SlowTurnMinutes: &bad}); err == nil {
		t.Fatal("expected slowTurnMinutes < 10 to fail validation")
	}
}
