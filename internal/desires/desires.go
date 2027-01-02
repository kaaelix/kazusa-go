package desires

import (
	"fmt"
	"math"
	"strings"
)

const (
	hourMS = 3_600_000.0
	arrow  = "→"
)

type StateBand struct {
	Name  string  `json:"name"`
	Min   float64 `json:"min"`
	Level float64 `json:"level"`
}

type DesireDef struct {
	Name        string  `json:"name"`
	Drain       float64 `json:"drain"`
	Description string  `json:"description"`
}

type DesireEffect struct {
	Target float64 `json:"target"`
	Rate   float64 `json:"rate"` // points per simulated hour
}

type ActiveEffect struct {
	TaskID   string                  `json:"taskId"`
	Until    int64                   `json:"until"`
	ByDesire map[string]DesireEffect `json:"byDesire"`
}

type DesireRecord struct {
	AnchorAt int64              `json:"anchorAt"`
	Levels   map[string]float64 `json:"levels"`
	Effects  *ActiveEffect      `json:"effects,omitempty"`
	Drain    map[string]float64 `json:"drain"`
}

type TaskRef struct {
	ID    string
	Until int64
}

type Config struct {
	States  []StateBand `json:"states"`
	Initial string      `json:"initial"`
	Catalog []DesireDef `json:"catalog"`
}

func DefaultConfig() Config {
	return Config{
		States: []StateBand{
			{Name: "depleted", Min: 0, Level: 10},
			{Name: "low", Min: 25, Level: 35},
			{Name: "fine", Min: 50, Level: 65},
			{Name: "full", Min: 80, Level: 100},
		},
		Initial: "fine",
		Catalog: []DesireDef{
			{Name: "energy", Drain: 4, Description: "Physical and mental wakefulness. Full is wide awake; depleted is barely keeping your eyes open."},
			{Name: "satiety", Drain: 8, Description: "Hunger and the pleasure of food. Full is well fed; depleted is starving."},
			{Name: "social", Drain: 2, Description: "Your social battery. Full is having had the right amount of people for who you are; depleted is lonely, or worn out by others."},
			{Name: "stimulation", Drain: 4, Description: "Fun and novelty. Full is engaged and entertained; depleted is bored stiff and restless."},
			{Name: "composure", Drain: 2, Description: "Calm, comfort and cleanliness. Full is relaxed and refreshed; depleted is frazzled, stressed or grimy."},
			{Name: "purpose", Drain: 2, Description: "Feeling useful and making progress. Full is accomplished; depleted is adrift or guilty about slacking."},
			{Name: "expression", Drain: 2, Description: "Having made or voiced what is inside you. Full is creatively spent; depleted is pent up and itching to create or say something."},
		},
	}
}

func clamp(v float64) float64 {
	return math.Min(100, math.Max(0, v))
}

// StateOf returns the state name a level falls into.
func StateOf(cfg Config, level float64) string {
	found := ""
	if len(cfg.States) > 0 {
		found = cfg.States[0].Name
	}
	for _, s := range cfg.States {
		if level >= s.Min {
			found = s.Name
		}
	}
	return found
}

// LevelOf returns the level a task targeting this state settles at.
func LevelOf(cfg Config, state string) (float64, bool) {
	for _, s := range cfg.States {
		if s.Name == state {
			return s.Level, true
		}
	}
	return 0, false
}

// DrainRates returns a character's drain rates, overrides first.
func DrainRates(cfg Config, rec *DesireRecord) map[string]float64 {
	rates := make(map[string]float64, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		r := d.Drain
		if rec != nil && rec.Drain != nil {
			if override, ok := rec.Drain[d.Name]; ok {
				r = override
			}
		}
		rates[d.Name] = r
	}
	return rates
}

// LevelsAt computes exact desire levels at sim timestamp `at` (ms).
func LevelsAt(cfg Config, rec *DesireRecord, at int64) map[string]float64 {
	initial, _ := LevelOf(cfg, cfg.Initial)
	levels := make(map[string]float64, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		start := initial
		if rec != nil {
			if v, ok := rec.Levels[d.Name]; ok {
				start = v
			}
		}
		if rec == nil {
			levels[d.Name] = start
			continue
		}
		now := at
		if rec.AnchorAt > now {
			now = rec.AnchorAt
		}
		effectEnd := rec.AnchorAt
		var eff *DesireEffect
		if rec.Effects != nil {
			if e, ok := rec.Effects.ByDesire[d.Name]; ok {
				eff = &e
				until := rec.Effects.Until
				if until < rec.AnchorAt {
					until = rec.AnchorAt
				}
				if until < now {
					effectEnd = until
				} else {
					effectEnd = now
				}
			}
		}
		lvl := start
		if eff != nil {
			step := (eff.Rate * float64(effectEnd-rec.AnchorAt)) / hourMS
			if eff.Target >= start {
				lvl = math.Min(eff.Target, start+step)
			} else {
				lvl = math.Max(eff.Target, start-step)
			}
		}
		rate := d.Drain
		if rec.Drain != nil {
			if r, ok := rec.Drain[d.Name]; ok {
				rate = r
			}
		}
		levels[d.Name] = clamp(lvl - (rate*float64(now-effectEnd))/hourMS)
	}
	return levels
}

// AnchorAt re-anchors at `at`, keeping effects and dropping names not in the catalog.
func AnchorAt(cfg Config, rec *DesireRecord, at int64) DesireRecord {
	anchor := at
	if rec != nil && rec.AnchorAt > anchor {
		anchor = rec.AnchorAt
	}
	drain := make(map[string]float64)
	if rec != nil {
		for _, d := range cfg.Catalog {
			if v, ok := rec.Drain[d.Name]; ok {
				drain[d.Name] = v
			}
		}
	}
	var eff *ActiveEffect
	if rec != nil && rec.Effects != nil {
		filtered := make(map[string]DesireEffect)
		for _, d := range cfg.Catalog {
			if e, ok := rec.Effects.ByDesire[d.Name]; ok {
				filtered[d.Name] = e
			}
		}
		eff = &ActiveEffect{
			TaskID:   rec.Effects.TaskID,
			Until:    rec.Effects.Until,
			ByDesire: filtered,
		}
	}
	return DesireRecord{
		AnchorAt: anchor,
		Levels:   LevelsAt(cfg, rec, at),
		Effects:  eff,
		Drain:    drain,
	}
}

// ResumeAfter shifts an offstage character's record from `from` to `to` without draining
// and preserves the remaining span of any active task effects.
func ResumeAfter(cfg Config, rec DesireRecord, from, to int64) DesireRecord {
	pausedAt := from
	if rec.AnchorAt > pausedAt {
		pausedAt = rec.AnchorAt
	}
	gap := to - pausedAt
	if gap <= 0 {
		return rec
	}
	held := AnchorAt(cfg, &rec, pausedAt)
	held.AnchorAt = to
	if held.Effects != nil {
		eff := *held.Effects
		eff.Until += gap
		held.Effects = &eff
	}
	return held
}

// StartEffects replaces the effects of an anchored record: each named desire moves toward
// its target state's level, arriving at task.Until. Naming a desire's current state means no change.
func StartEffects(cfg Config, rec DesireRecord, task TaskRef, effects map[string]string) DesireRecord {
	span := task.Until - rec.AnchorAt
	if span < 1 {
		span = 1
	}
	hours := float64(span) / hourMS
	byDesire := make(map[string]DesireEffect)
	for name, state := range effects {
		target, hasTarget := LevelOf(cfg, state)
		start, hasStart := rec.Levels[name]
		if !hasTarget || !hasStart {
			continue
		}
		if StateOf(cfg, start) == state {
			continue
		}
		byDesire[name] = DesireEffect{
			Target: target,
			Rate:   math.Abs(target-start) / hours,
		}
	}
	next := DesireRecord{
		AnchorAt: rec.AnchorAt,
		Levels:   rec.Levels,
		Drain:    rec.Drain,
	}
	if len(byDesire) > 0 {
		next.Effects = &ActiveEffect{
			TaskID:   task.ID,
			Until:    task.Until,
			ByDesire: byDesire,
		}
	}
	return next
}

// FeelingsLine formats the one-line state summary read by the character's brain.
func FeelingsLine(cfg Config, levels map[string]float64) string {
	parts := make([]string, 0, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		parts = append(parts, d.Name+": "+StateOf(cfg, levels[d.Name]))
	}
	return strings.Join(parts, "; ")
}

// Transitions returns every `current→afterwards` value across the configured states.
func Transitions(cfg Config) []string {
	out := make([]string, 0, len(cfg.States)*len(cfg.States))
	for _, from := range cfg.States {
		for _, to := range cfg.States {
			out = append(out, from.Name+arrow+to.Name)
		}
	}
	return out
}

// TargetOf returns the afterwards state of a `current→afterwards` value.
func TargetOf(transition string) string {
	idx := strings.Index(transition, arrow)
	if idx < 0 {
		return transition
	}
	return transition[idx+len(arrow):]
}

// IsUnchanged reports whether a `current→afterwards` value names no change.
func IsUnchanged(transition string) bool {
	idx := strings.Index(transition, arrow)
	if idx < 0 {
		return transition == ""
	}
	return transition[:idx] == TargetOf(transition)
}

// AfterwardsParameter returns the JSON schema for `start_task`'s `afterwards` parameter.
func AfterwardsParameter(cfg Config) map[string]any {
	desireLines := make([]string, 0, len(cfg.Catalog))
	names := make([]string, 0, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		desireLines = append(desireLines, d.Name+": "+d.Description)
		names = append(names, d.Name)
	}
	levelNames := make([]string, 0, len(cfg.States))
	for _, s := range cfg.States {
		levelNames = append(levelNames, s.Name)
	}
	return map[string]any{
		"type":                 "object",
		"description":          strings.Join(desireLines, "\n") + "\nLevels, lowest first: " + strings.Join(levelNames, ", ") + ".",
		"propertyNames":        map[string]any{"enum": names},
		"additionalProperties": map[string]any{"type": "string"},
	}
}

// DelayAfterwardsParameter returns `delay_task`'s copy pointing at `start_task`.
func DelayAfterwardsParameter() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": map[string]any{"type": "string"},
	}
}

// ParseAfterwards validates `start_task`/`delay_task`'s `afterwards` object against
// the catalog and state levels (mirroring `desires/register.ts:108-122`).
// Returns a map of desire name -> target state name for desires that actually change.
func ParseAfterwards(cfg Config, raw any) (map[string]string, error) {
	validDesires := make(map[string]bool, len(cfg.Catalog))
	desireNames := make([]string, 0, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		validDesires[d.Name] = true
		desireNames = append(desireNames, d.Name)
	}
	validStates := make(map[string]bool, len(cfg.States))
	stateNames := make([]string, 0, len(cfg.States))
	for _, s := range cfg.States {
		validStates[s.Name] = true
		stateNames = append(stateNames, s.Name)
	}
	effRaw, ok := raw.(map[string]any)
	if !ok || effRaw == nil {
		return nil, fmt.Errorf(
			"invalid afterwards: expected object mapping desire names (%s) to \"<current>→<afterwards>\" transitions using levels [%s] (or {} if none change)",
			strings.Join(desireNames, ", "),
			strings.Join(stateNames, ", "),
		)
	}
	targets := make(map[string]string)
	for k, v := range effRaw {
		name := strings.TrimSpace(k)
		if !validDesires[name] {
			return nil, fmt.Errorf(
				"invalid afterwards: unknown desire %q (valid desires: %s)",
				k, strings.Join(desireNames, ", "),
			)
		}
		sv, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf(
				"invalid afterwards: %q must be a \"<current>→<afterwards>\" string using levels [%s]",
				name, strings.Join(stateNames, ", "),
			)
		}
		norm := strings.TrimSpace(strings.ReplaceAll(sv, "->", arrow))
		idx := strings.Index(norm, arrow)
		if idx <= 0 {
			return nil, fmt.Errorf(
				"invalid afterwards: %q=%q must be a \"<current>→<afterwards>\" transition using levels [%s] (e.g. \"low→full\")",
				name, sv, strings.Join(stateNames, ", "),
			)
		}
		from := strings.TrimSpace(norm[:idx])
		to := strings.TrimSpace(norm[idx+len(arrow):])
		if !validStates[from] || !validStates[to] {
			return nil, fmt.Errorf(
				"invalid afterwards: %q=%q uses invalid level (valid levels, lowest first: %s; e.g. \"depleted→full\")",
				name, sv, strings.Join(stateNames, ", "),
			)
		}
		if from == to {
			continue
		}
		targets[name] = to
	}
	return targets, nil
}
