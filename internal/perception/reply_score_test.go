package perception

import "testing"

func TestWeighReplyAndPatience(t *testing.T) {
	w := DefaultReplyWeights()
	verdict, ok := WeighReply(
		map[string]string{"need": "STUCK", "pull": "FRIEND", "free": "YES", "spark": "STRONG"},
		HabitOrdinary,
		ReplyCounts{Texts: 1},
		w,
	)
	if !ok || verdict.When != "now" || verdict.Minutes != 0.25 {
		t.Fatalf("expected immediate reply for STUCK, got %+v ok=%v", verdict, ok)
	}

	verdictSleep, _ := WeighReply(
		map[string]string{"need": "ASK", "pull": "FRIEND", "free": "NO", "spark": "NO"},
		HabitOrdinary,
		ReplyCounts{Asleep: true},
		w,
	)
	if verdictSleep.When != "break" {
		t.Fatalf("expected break (morning) when asleep, got %+v", verdictSleep)
	}

	again := DefaultAgainConfig()
	wait, ok := Patience(
		map[string]string{"left": "ASK", "pull": "FRIEND", "free": "YES"},
		HabitSlow,
		again,
		0,
	)
	if !ok || wait != 60 {
		t.Fatalf("expected 3*10*2*1=60 min patience, got %v ok=%v", wait, ok)
	}
}

func TestBrainSlotsHeadStart(t *testing.T) {
	clock := 0.0
	slots := NewBrainSlots(func() float64 { return clock })
	var order []string
	if !slots.Acquire("a", 1, func() { order = append(order, "a") }, 0) {
		t.Fatal("expected slot a immediately")
	}
	clock = 100
	slots.Acquire("npc", 1, func() { order = append(order, "npc") }, 0)
	clock = 200
	hs := HeadStartMs([]StimulusPriority{{ByPlayer: true, OneToOne: true}})
	slots.Acquire("playerTarget", 1, func() { order = append(order, "playerTarget") }, hs)
	slots.Release("a", 1)
	if len(order) != 1 || order[0] != "playerTarget" {
		t.Fatalf("expected playerTarget head-start first, got %v", order)
	}
}

func TestClassifyFailureCause(t *testing.T) {
	c := ClassifyFailureCause(`No API key found for provider "openrouter"`, "")
	if c.Reason != ReasonNoKey || c.Provider != "openrouter" {
		t.Fatalf("unexpected cause: %+v", c)
	}
	c2 := ClassifyFailureCause("HTTP 429 rate limit exceeded", "deepseek")
	if c2.Reason != "" || c2.Provider != "deepseek" {
		t.Fatalf("expected unknown HTTP text to preserve provider without guessing reason (failure-reason.ts:187-191), got %+v", c2)
	}
	c3 := ClassifyFailureCauseWithProfiles("context window exceeded", "deepseek", "", nil, 0)
	if c3.Reason != ReasonContextOverflow || c3.Provider != "deepseek" {
		t.Fatalf("unexpected cause3: %+v", c3)
	}
}
