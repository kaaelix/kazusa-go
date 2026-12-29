package perception

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestDecisionDatabaseWindowAndTies(t *testing.T) {
	db, err := OpenDecisionDatabase(filepath.Join(t.TempDir(), "decisions.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_ = db.Record("a", DecisionRecord{
		SimTime:  100,
		WallTime: 1,
		Outcome:  "ignored",
		Lines:    []PassedLine{{MessageID: "m1", ChatID: "direct:b", Sender: "b", Excerpt: "hi"}},
	})
	_ = db.Record("a", DecisionRecord{
		SimTime:  200,
		WallTime: 2,
		Outcome:  "deferred",
		Lines:    []PassedLine{{MessageID: "m2", ChatID: "direct:c", Sender: "c", Excerpt: "yo"}},
	})
	_ = db.Record("b", DecisionRecord{
		SimTime:  200,
		WallTime: 3,
		Outcome:  "ignored",
		Lines:    []PassedLine{{MessageID: "m3", ChatID: "direct:d", Sender: "d", Excerpt: "hey"}},
	})

	// Limit 1 must keep BOTH rows tied at sim_time=200!
	rows, err := db.Window(DecisionWindow{Limit: 1})
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 tied rows at edge sim_time=200, got %d err=%v", len(rows), err)
	}
	filtered, err := db.Window(DecisionWindow{Limit: 10, Without: []string{"c"}})
	if err != nil || len(filtered) != 2 {
		t.Fatalf("expected 2 rows without sender c, got %d err=%v", len(filtered), err)
	}
}

func TestBrainTurnsAndWithFailure(t *testing.T) {
	cost1 := 0.01
	cost2 := 0.02
	rows := []TranscriptRow{
		{EntryID: "u1", Role: "user", Content: "Hello", TS: 100},
		{
			EntryID: "a1", Role: "assistant", RunID: "run1", TS: 110,
			Usage: &BrainUsage{Input: 10, Output: 5, Total: 15, Cost: &cost1},
			Content: []map[string]any{
				{"type": "thinking", "thinking": "hmm"},
				{"type": "toolCall", "id": "tc1", "name": "speak", "arguments": map[string]any{"text": "hi"}},
			},
		},
		{EntryID: "tr1", Role: "toolResult", CallID: "tc1", Content: "sent", IsError: false},
		{
			EntryID: "a2", Role: "assistant", RunID: "run1", TS: 120,
			Usage:   &BrainUsage{Input: 12, Output: 8, Total: 20, Cost: &cost2},
			Content: []map[string]any{{"type": "text", "text": "done"}},
		},
		{EntryID: "u2", Role: "user", Content: "Ping", TS: 200},
	}

	turns := BrainTurns(rows)
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns (run1 + waiting), got %d", len(turns))
	}
	if turns[0].Usage == nil || turns[0].Usage.Total != 35 {
		t.Fatalf("expected aggregated total=35, got %+v", turns[0].Usage)
	}
	if turns[0].Calls[0].Steps[1].Result != "sent" {
		t.Fatalf("expected tool result linked, got %+v", turns[0].Calls[0].Steps[1])
	}
	withFail := WithFailure(turns, &RunFailure{RunID: "run2", Error: "no credit", At: 210, Reason: "billing"})
	if withFail[1].Error != "no credit" {
		t.Fatalf("expected waiting turn annotated with failure, got %+v", withFail[1])
	}
}

func TestRunLimiterAndSleepRoom(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxModelCalls = 4
	rl := NewRunLimiter(cfg, nil, nil)
	ctx, dispose := rl.Begin(context.Background(), "arona", "r1")
	defer dispose()

	rl.OnModelStart("r1", "c1")
	rl.OnModelStart("r1", "c2")
	// Wrap-up zone (4-2=2): non-speech tools refused, speech & memory tools allowed.
	if ok, why := rl.CheckToolCall("r1", "read_wiki", "t1", false); ok || why != "out-of-time" {
		t.Fatalf("expected out-of-time block, got ok=%v why=%s", ok, why)
	}
	if ok, _ := rl.CheckToolCall("r1", "speak", "t2", false); !ok {
		t.Fatal("expected speak allowed during wrap-up")
	}
	if ok, _ := rl.CheckToolCall("r1", "remember", "t3", false); !ok {
		t.Fatal("expected remember allowed during wrap-up")
	}
	rl.RoomForSleep("arona")
	if ok, _ := rl.CheckToolCall("r1", "read_wiki", "t4", false); !ok {
		t.Fatal("expected read_wiki allowed after RoomForSleep")
	}
	if ctx.Err() != nil {
		t.Fatal("expected context still alive")
	}
}

func TestPerceptionEngineBurstDedupeHoldBackDrain(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "p.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	decDB, _ := OpenDecisionDatabase(":memory:")
	defer decDB.Close()

	now := int64(100_000)
	cfg := DefaultConfig()
	eng := NewPerceptionEngine(cfg, st, decDB, NewBrainSlots(nil), NewRunLimiter(cfg, nil, nil), func() int64 { return now })

	var delivered []Delivery
	eng.SetDeliver(func(d Delivery) error {
		delivered = append(delivered, d)
		return nil
	})

	// Receive 2 messages in burst from same sender + duplicate.
	if !eng.Receive("arona", PendingItem{ID: "m1", SessionKey: "agent:arona:chat:direct:kazusa", Sender: "kazusa", Text: "Hey", Timestamp: now}) {
		t.Fatal("expected m1 accepted")
	}
	if eng.Receive("arona", PendingItem{ID: "m1", SessionKey: "agent:arona:chat:direct:kazusa", Sender: "kazusa", Text: "Hey", Timestamp: now}) {
		t.Fatal("expected duplicate m1 rejected")
	}
	eng.Receive("arona", PendingItem{ID: "m2", SessionKey: "agent:arona:chat:direct:kazusa", Sender: "kazusa", Text: "You there?", Timestamp: now + 5000})

	ps := LoadPerceptionState(st, "arona")
	if len(ps.Pending) != 1 || len(ps.Pending[0].BurstKeys) != 1 {
		t.Fatalf("expected 1 coalesced burst item, got %+v", ps.Pending)
	}

	// LetGo hold-back check.
	eng.MarkLetGo("arona", "agent:arona:chat:group:g1", 60_000, 1)
	if held, _ := eng.HoldBack("arona", "agent:arona:chat:group:g1"); !held {
		t.Fatal("expected first send held back")
	}
	if held, _ := eng.HoldBack("arona", "agent:arona:chat:group:g1"); held {
		t.Fatal("expected second send released after holds exhausted")
	}

	// Drain & complete run.
	if !eng.Drain("arona") || len(delivered) != 1 {
		t.Fatalf("expected 1 delivery drained, got %d", len(delivered))
	}
	eng.Ended("arona", delivered[0].ID, false)

	// Outage backoff triggers on 3rd failure.
	eng.NoteRunOutcome("arona", "r1", false, "500 error", "openrp")
	eng.NoteRunOutcome("arona", "r2", false, "500 error", "openrp")
	eng.NoteRunOutcome("arona", "r3", false, "500 error", "openrp")
	psAfter := LoadPerceptionState(st, "arona")
	if psAfter.Outage.Failures != 3 || psAfter.Outage.Until == 0 {
		t.Fatalf("expected outage backoff active, got %+v", psAfter.Outage)
	}
}

func TestClassifyFailureCauseWithProfilesAndLatency(t *testing.T) {
	now := int64(1000)
	profiles := map[string]*providers.ProfileStats{
		"openrp:a": {CooldownUntil: now + 5000, CooldownReason: "rate_limit"},
		"openrp:b": {DisabledUntil: now + 5000, DisabledReason: "billing"},
	}
	// Fixable ("billing") must outrank transient ("rate_limit").
	cause := ClassifyFailureCauseWithProfiles(
		"Prepared auth profiles are temporarily unavailable for openrp/default",
		"",
		"",
		profiles,
		now,
	)
	if cause.Reason != ReasonBilling || cause.Provider != "openrp" {
		t.Fatalf("expected billing/openrp, got %+v", cause)
	}
	ms := LatencyMS(0, []float64{1, 10}, func() float64 { return 0.5 })
	if ms != 60_000 {
		t.Fatalf("expected 60000ms at anchor 1 with midpoint jitter, got %d", ms)
	}
}
