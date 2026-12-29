package desires

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDesiresParity(t *testing.T) {
	cfg := DefaultConfig()
	t0Time, _ := time.Parse(time.RFC3339, "2026-10-27T08:00:00.000Z")
	t0 := t0Time.UnixMilli()
	mins := func(n int64) int64 { return t0 + n*60_000 }
	withSatiety := func(s float64) DesireRecord {
		rec := AnchorAt(cfg, nil, t0)
		rec.Levels["satiety"] = s
		return rec
	}

	t.Run("starts in initial state and drains linearly, clamped at 0", func(t *testing.T) {
		rec := AnchorAt(cfg, nil, t0)
		if rec.Levels["satiety"] != 65 {
			t.Fatalf("expected 65, got %v", rec.Levels["satiety"])
		}
		if got := LevelsAt(cfg, &rec, mins(300))["satiety"]; got != 25 {
			t.Fatalf("expected 25, got %v", got)
		}
		if got := LevelsAt(cfg, &rec, mins(1200))["satiety"]; got != 0 {
			t.Fatalf("expected 0, got %v", got)
		}
	})

	t.Run("uses per-character drain overrides and DrainRates", func(t *testing.T) {
		rec := AnchorAt(cfg, nil, t0)
		rec.Drain = map[string]float64{"satiety": 1}
		if got := LevelsAt(cfg, &rec, mins(60))["satiety"]; got != 64 {
			t.Fatalf("expected 64, got %v", got)
		}
		rates := DrainRates(cfg, &rec)
		if rates["satiety"] != 1 || rates["energy"] != 4 {
			t.Fatalf("unexpected DrainRates: %+v", rates)
		}
	})

	t.Run("StartEffects moves toward target by planned end then drains", func(t *testing.T) {
		rec := StartEffects(cfg, withSatiety(25), TaskRef{ID: "meal", Until: mins(30)}, map[string]string{"satiety": "full"})
		if got := LevelsAt(cfg, &rec, mins(15))["satiety"]; got != 62.5 {
			t.Fatalf("expected 62.5, got %v", got)
		}
		if got := LevelsAt(cfg, &rec, mins(30))["satiety"]; got != 100 {
			t.Fatalf("expected 100, got %v", got)
		}
		if got := LevelsAt(cfg, &rec, mins(90))["satiety"]; got != 92 {
			t.Fatalf("expected 92, got %v", got)
		}
		if got := LevelsAt(cfg, &rec, mins(30))["energy"]; got != 63 {
			t.Fatalf("expected 63, got %v", got)
		}
	})

	t.Run("moves down toward lower target and treats same state as no change", func(t *testing.T) {
		rec := StartEffects(cfg, AnchorAt(cfg, nil, t0), TaskRef{ID: "party", Until: mins(120)}, map[string]string{"social": "low"})
		if got := LevelsAt(cfg, &rec, mins(60))["social"]; got != 50 {
			t.Fatalf("expected 50, got %v", got)
		}
		if got := LevelsAt(cfg, &rec, mins(120))["social"]; got != 35 {
			t.Fatalf("expected 35, got %v", got)
		}
		same := AnchorAt(cfg, nil, t0)
		same.Levels = map[string]float64{"energy": 30}
		unchanged := StartEffects(cfg, same, TaskRef{ID: "late", Until: mins(60)}, map[string]string{"energy": "low", "satiety": "fine"})
		if unchanged.Effects != nil {
			t.Fatalf("expected nil effects, got %+v", unchanged.Effects)
		}
		if got := LevelsAt(cfg, &unchanged, mins(60))["energy"]; got != 26 {
			t.Fatalf("expected 26, got %v", got)
		}
	})

	t.Run("interrupted effect and delayed restatement", func(t *testing.T) {
		meal := StartEffects(cfg, withSatiety(25), TaskRef{ID: "meal", Until: mins(30)}, map[string]string{"satiety": "full"})
		interrupted := StartEffects(cfg, AnchorAt(cfg, &meal, mins(15)), TaskRef{ID: "chat", Until: mins(75)}, map[string]string{})
		if interrupted.Effects != nil {
			t.Fatalf("expected nil effects")
		}
		if got := LevelsAt(cfg, &interrupted, mins(75))["satiety"]; got != 54.5 {
			t.Fatalf("expected 54.5, got %v", got)
		}

		meal2 := StartEffects(cfg, withSatiety(25), TaskRef{ID: "meal", Until: mins(30)}, map[string]string{"satiety": "fine"})
		delayed := StartEffects(cfg, AnchorAt(cfg, &meal2, mins(60)), TaskRef{ID: "meal", Until: mins(90)}, map[string]string{"satiety": "full"})
		if delayed.Levels["satiety"] != 61 {
			t.Fatalf("expected 61, got %v", delayed.Levels["satiety"])
		}
		if got := LevelsAt(cfg, &delayed, mins(75))["satiety"]; got != 80.5 {
			t.Fatalf("expected 80.5, got %v", got)
		}
		if got := LevelsAt(cfg, &delayed, mins(90))["satiety"]; got != 100 {
			t.Fatalf("expected 100, got %v", got)
		}
	})

	t.Run("ResumeAfter pauses drain and preserves remaining effect span", func(t *testing.T) {
		meal := StartEffects(cfg, withSatiety(25), TaskRef{ID: "meal", Until: mins(30)}, map[string]string{"satiety": "full"})
		back := mins(15 + 24*60)
		resumed := ResumeAfter(cfg, meal, mins(15), back)
		if resumed.AnchorAt != back || resumed.Levels["satiety"] != 62.5 {
			t.Fatalf("unexpected resumed state: %+v", resumed)
		}
		if got := LevelsAt(cfg, &resumed, back+15*60_000)["satiety"]; got != 100 {
			t.Fatalf("expected 100 after remaining 15m, got %v", got)
		}
		noop := ResumeAfter(cfg, resumed, back, back)
		if noop.AnchorAt != back {
			t.Fatalf("expected noop when gap <= 0")
		}
	})

	t.Run("rendering, transitions, and schema parameters", func(t *testing.T) {
		levels := AnchorAt(cfg, nil, t0).Levels
		levels["satiety"] = 30
		wantLine := "energy: fine; satiety: low; social: fine; stimulation: fine; composure: fine; purpose: fine; expression: fine"
		if got := FeelingsLine(cfg, levels); got != wantLine {
			t.Fatalf("got %q, want %q", got, wantLine)
		}

		tr := Transitions(cfg)
		if len(tr) != 16 || !slices.Contains(tr, "low→full") {
			t.Fatalf("unexpected transitions: %v", tr)
		}
		if TargetOf("low→full") != "full" || !IsUnchanged("fine→fine") || IsUnchanged("low→full") {
			t.Fatalf("transition helpers broken")
		}

		param := AfterwardsParameter(cfg)
		desc, _ := param["description"].(string)
		if !strings.Contains(desc, "Levels, lowest first: depleted, low, fine, full.") {
			t.Fatalf("missing levels prose: %q", desc)
		}
		dp := DelayAfterwardsParameter()
		if dp["type"] != "object" {
			t.Fatalf("unexpected delay param: %+v", dp)
		}
	})

	t.Run("ParseAfterwards validates keys, transitions, and unchanged values", func(t *testing.T) {
		if _, err := ParseAfterwards(cfg, nil); err == nil {
			t.Fatal("expected nil afterwards to fail")
		}
		if _, err := ParseAfterwards(cfg, map[string]any{"hunger": "low→full"}); err == nil {
			t.Fatal("expected unknown desire key to fail")
		}
		if _, err := ParseAfterwards(cfg, map[string]any{"satiety": "satisfied"}); err == nil {
			t.Fatal("expected non-transition value to fail")
		}
		if _, err := ParseAfterwards(cfg, map[string]any{"satiety": "depleted→recovered"}); err == nil {
			t.Fatal("expected invalid target level to fail")
		}
		empty, err := ParseAfterwards(cfg, map[string]any{})
		if err != nil || len(empty) != 0 {
			t.Fatalf("expected empty object valid, got %v err=%v", empty, err)
		}
		got, err := ParseAfterwards(cfg, map[string]any{
			"satiety": "depleted->full",
			"energy":  "low→fine",
			"social":  "fine→fine",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["satiety"] != "full" || got["energy"] != "fine" || len(got) != 2 {
			t.Fatalf("unexpected parsed targets: %+v", got)
		}
	})
}
