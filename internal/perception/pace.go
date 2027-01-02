package perception

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// SimulationSettings mirrors SimulationSettingsSchema in kazusa-ref `packages/client/src/index.ts` (#280).
type SimulationSettings struct {
	// SlowAfterHours is either float64 in [1, 720] or the literal string "never".
	SlowAfterHours     any     `json:"slowAfterHours"`
	SlowTurnMinutes    int     `json:"slowTurnMinutes"`
	MinActivityMinutes float64 `json:"minActivityMinutes"`
}

// SimulationOverrides mirrors SimulationOverridesSchema (partial SimulationSettings).
type SimulationOverrides struct {
	SlowAfterHours     any      `json:"slowAfterHours,omitempty"`
	SlowTurnMinutes    *int     `json:"slowTurnMinutes,omitempty"`
	MinActivityMinutes *float64 `json:"minActivityMinutes,omitempty"`
}

// SimulationSettingsResponse mirrors SimulationSettingsResponseSchema (#280).
type SimulationSettingsResponse struct {
	Inherited SimulationSettings  `json:"inherited"`
	Overrides SimulationOverrides `json:"overrides"`
	Effective SimulationSettings  `json:"effective"`
}

// DefaultSimulationSettings returns Kazusa's defaults from `simulation/settings.ts:245-255`.
func DefaultSimulationSettings() SimulationSettings {
	return SimulationSettings{
		SlowAfterHours:     6.0,
		SlowTurnMinutes:    90,
		MinActivityMinutes: 10.0,
	}
}

func validateSlowAfterHours(v any) (any, error) {
	switch x := v.(type) {
	case string:
		if x == "never" {
			return "never", nil
		}
		return nil, fmt.Errorf("slowAfterHours must be 1..720 or \"never\"")
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 1 || x > 720 {
			return nil, fmt.Errorf("slowAfterHours must be between 1 and 720")
		}
		return x, nil
	case int:
		if x < 1 || x > 720 {
			return nil, fmt.Errorf("slowAfterHours must be between 1 and 720")
		}
		return float64(x), nil
	case json.Number:
		f, err := x.Float64()
		if err != nil || f < 1 || f > 720 {
			return nil, fmt.Errorf("slowAfterHours must be between 1 and 720")
		}
		return f, nil
	default:
		return nil, fmt.Errorf("slowAfterHours must be 1..720 or \"never\"")
	}
}

// ValidateSimulationOverrides validates and normalizes SimulationOverrides matching SimulationOverridesSchema.
func ValidateSimulationOverrides(in SimulationOverrides) (SimulationOverrides, error) {
	var out SimulationOverrides
	if in.SlowAfterHours != nil {
		v, err := validateSlowAfterHours(in.SlowAfterHours)
		if err != nil {
			return out, err
		}
		out.SlowAfterHours = v
	}
	if in.SlowTurnMinutes != nil {
		m := *in.SlowTurnMinutes
		if m < 10 || m > 720 {
			return out, fmt.Errorf("slowTurnMinutes must be between 10 and 720")
		}
		out.SlowTurnMinutes = &m
	}
	if in.MinActivityMinutes != nil {
		m := *in.MinActivityMinutes
		if math.IsNaN(m) || math.IsInf(m, 0) || m < 1 {
			return out, fmt.Errorf("minActivityMinutes must be >= 1")
		}
		out.MinActivityMinutes = &m
	}
	return out, nil
}

// SimulationSettingsStore persists world SimulationOverrides in world_state and caches them in RAM.
type SimulationSettingsStore struct {
	mu        sync.RWMutex
	st        *store.Store
	inherited SimulationSettings
	overrides SimulationOverrides
}

func NewSimulationSettingsStore(st *store.Store) *SimulationSettingsStore {
	return NewSimulationSettingsStoreWithBase(st, DefaultSimulationSettings())
}

// NewSimulationSettingsStoreWithBase initializes a SimulationSettingsStore with custom inherited world config defaults.
func NewSimulationSettingsStoreWithBase(st *store.Store, inherited SimulationSettings) *SimulationSettingsStore {
	ss := &SimulationSettingsStore{
		st:        st,
		inherited: inherited,
	}
	if st != nil {
		var saved SimulationOverrides
		if st.GetWorldJSON("simulation_settings", &saved) {
			if valid, err := ValidateSimulationOverrides(saved); err == nil {
				ss.overrides = valid
			}
		}
	}
	return ss
}

func (ss *SimulationSettingsStore) Effective() SimulationSettings {
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	eff := ss.inherited
	if ss.overrides.SlowAfterHours != nil {
		eff.SlowAfterHours = ss.overrides.SlowAfterHours
	}
	if ss.overrides.SlowTurnMinutes != nil {
		eff.SlowTurnMinutes = *ss.overrides.SlowTurnMinutes
	}
	if ss.overrides.MinActivityMinutes != nil {
		eff.MinActivityMinutes = *ss.overrides.MinActivityMinutes
	}
	return eff
}

func (ss *SimulationSettingsStore) Read() SimulationSettingsResponse {
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	eff := ss.inherited
	if ss.overrides.SlowAfterHours != nil {
		eff.SlowAfterHours = ss.overrides.SlowAfterHours
	}
	if ss.overrides.SlowTurnMinutes != nil {
		eff.SlowTurnMinutes = *ss.overrides.SlowTurnMinutes
	}
	if ss.overrides.MinActivityMinutes != nil {
		eff.MinActivityMinutes = *ss.overrides.MinActivityMinutes
	}
	return SimulationSettingsResponse{
		Inherited: ss.inherited,
		Overrides: ss.overrides,
		Effective: eff,
	}
}

func (ss *SimulationSettingsStore) Save(raw SimulationOverrides) (SimulationSettingsResponse, error) {
	valid, err := ValidateSimulationOverrides(raw)
	if err != nil {
		return SimulationSettingsResponse{}, err
	}
	ss.mu.Lock()
	st := ss.st
	ss.mu.Unlock()
	if st != nil {
		if err := st.SetWorldJSON("simulation_settings", valid); err != nil {
			return SimulationSettingsResponse{}, err
		}
	}
	ss.mu.Lock()
	ss.overrides = valid
	ss.mu.Unlock()
	return ss.Read(), nil
}

// PaceRecord tracks when a character last heard from a player and last began a turn (sim ms).
// Mirrors `Pace` in kazusa-ref `perception/pace.ts:187-195` (#280).
type PaceRecord struct {
	PlayerAt int64 `json:"playerAt,omitempty"`
	TurnAt   int64 `json:"turnAt,omitempty"`
}

// SlowedUntil returns the sim timestamp (ms) of a slowed character's next allowed turn,
// or (0, false) when running at full pace. Mirrors `slowedUntil` in `perception/pace.ts:205-221`.
func SlowedUntil(pace PaceRecord, cfg SimulationSettings, sleeping bool, taskEndMS, nowMS int64) (int64, bool) {
	var hours float64
	ok := false
	switch v := cfg.SlowAfterHours.(type) {
	case float64:
		hours, ok = v, true
	case int:
		hours, ok = float64(v), true
	case json.Number:
		if f, err := v.Float64(); err == nil {
			hours, ok = f, true
		}
	}
	if !ok || math.IsNaN(hours) || math.IsInf(hours, 0) || hours <= 0 || pace.PlayerAt == clock.NEVER {
		return 0, false
	}
	if nowMS-pace.PlayerAt < int64(hours*3_600_000) {
		return 0, false
	}
	next := int64(clock.NEVER)
	if pace.TurnAt != clock.NEVER {
		next = pace.TurnAt + int64(cfg.SlowTurnMinutes)*60_000
	}
	if sleeping && taskEndMS > next {
		next = taskEndMS
	}
	return next, true
}
