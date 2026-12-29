package perception

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type fakeSpeech struct {
	current     *CurrentSpeech
	peerTyping  bool
	interrupted []*SpeechHandoff
}

func (f *fakeSpeech) Current(string) *CurrentSpeech   { return f.current }
func (f *fakeSpeech) PeerTyping(string, string) bool  { return f.peerTyping }
func (f *fakeSpeech) Interrupt(_ string, h *SpeechHandoff) bool {
	if f.current == nil {
		return false
	}
	f.interrupted = append(f.interrupted, h)
	return true
}

type fakeConvs struct{ tuned []string }

func (f *fakeConvs) TuneOut(_, conv string) bool {
	f.tuned = append(f.tuned, conv)
	return true
}

func newTestEngine(t *testing.T, simNow *int64) (*PerceptionEngine, *store.Store, *DecisionDatabase) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "orc.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	decDB, err := OpenDecisionDatabase(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = decDB.Close() })
	cfg := DefaultConfig()
	eng := NewPerceptionEngine(cfg, st, decDB, NewBrainSlots(nil), NewRunLimiter(cfg, nil, nil), func() int64 { return *simNow })
	t.Cleanup(eng.Dispose)
	return eng, st, decDB
}

func TestFormatDeliveryMessageAndDeterministicID(t *testing.T) {
	ts := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC).UnixMilli()
	if got := FormatSessionHeader("agent:kazusa:chat:direct:bob"); got != "chat:direct:bob" {
		t.Fatalf("unexpected header: %s", got)
	}
	id, sk := CheckInKey("kazusa", "t1", "2026-12-28T11:00:00Z")
	if id != "task-deadline:t1:2026-12-28T11:00:00Z" || sk != "agent:kazusa:tasks" {
		t.Fatalf("unexpected checkInKey: %s %s", id, sk)
	}
	a := PendingItem{ID: "m1", SessionKey: "agent:kazusa:chat:direct:bob", Sender: "bob", SenderName: "Bob", Text: "yo", Timestamp: ts}
	b := PendingItem{ID: "s1", SessionKey: "agent:kazusa:tasks", Sender: "world", Text: "rain started", Timestamp: ts}
	d1 := DeliveryOf("kazusa", []PendingItem{a, b}, "followup", ts, ts, &Guidance{Names: []string{GuidanceLifecycle}, Text: "pick a task"})
	d2 := DeliveryOf("kazusa", []PendingItem{b, a}, "followup", ts, ts, nil)
	if d1.ID != d2.ID {
		t.Fatalf("expected order-independent deterministic delivery ID: %s vs %s", d1.ID, d2.ID)
	}
	if !strings.HasPrefix(d1.Message, "[Mon 2026-12-28 10:00]\n") ||
		!strings.Contains(d1.Message, "(chat:direct:bob): yo") ||
		!strings.Contains(d1.Message, "rain started") ||
		!strings.Contains(d1.Message, "pick a task") {
		t.Fatalf("unexpected formatted message:\n%s", d1.Message)
	}
}

func TestWeighDecisionRestBreakAndSilence(t *testing.T) {
	now := int64(1_000_000)
	task := &ActiveTaskRef{ID: "t1", Type: "study", Description: "reading", EndAt: time.UnixMilli(now + 10*60_000).UTC().Format(time.RFC3339)}
	facts := ReplyFacts{
		Habit:   HabitOrdinary,
		Weights: DefaultReplyWeights(),
		Again:   DefaultAgainConfig(),
		Counts:  ReplyCounts{Texts: 1},
	}
	restItem := PendingItem{ID: "r1", SessionKey: "agent:k:chat:direct:x", Sender: "x", Text: "ok"}
	dec, tr, ok := WeighDecision(facts, map[string]DecisionAnswer{
		"need":  {Type: "choice", Choice: "NOTHING"},
		"pull":  {Type: "choice", Choice: "NONE"},
		"free":  {Type: "choice", Choice: "NO"},
		"spark": {Type: "choice", Choice: "NO"},
		"duty":  {Type: "choice", Choice: "NO"},
	}, task, restItem, now)
	if !ok || dec.Action != AttentionIgnore || !tr.Rests || tr.Closes == nil {
		t.Fatalf("expected REST with closes spec, got ok=%v dec=%+v tr=%+v", ok, dec, tr)
	}

	silItem := PendingItem{ID: "sil1", SessionKey: "agent:k:chat:direct:x", Sender: "x", Text: "?", Silence: &SilenceMeta{MessageID: "orig", Looks: 0, Since: now}}
	silFacts := ReplyFacts{About: "silence", Habit: HabitOrdinary, Again: DefaultAgainConfig()}
	sdec, str, sok := WeighDecision(silFacts, map[string]DecisionAnswer{
		"left": {Type: "choice", Choice: "ASK"},
		"pull": {Type: "choice", Choice: "SOME"},
		"free": {Type: "choice", Choice: "YES"},
	}, nil, silItem, now)
	if !sok || sdec.Action != AttentionQueueNext || str.Choice != "WAIT" || str.LookAt == nil || *str.LookAt <= now {
		t.Fatalf("expected silence WAIT with future lookAt, got ok=%v dec=%+v tr=%+v", sok, sdec, str)
	}
}

func TestDrainStatePausedPlayedBusyReviewAndTuneOut(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	eng, st, decDB := newTestEngine(t, &now)
	convs := &fakeConvs{}
	eng.AttachConversations(convs)

	// Paused world freezes non-system agents.
	eng.SetHooks(PerceptionHooks{ClockSpeed: func() float64 { return 0 }})
	eng.Receive("kazusa", PendingItem{ID: "p1", SessionKey: "agent:kazusa:chat:direct:bob", Sender: "bob", Text: "hi", Timestamp: now})
	if d := eng.DrainState("kazusa"); d != nil {
		t.Fatalf("expected nil while paused, got %+v", d)
	}

	// Played clears non-custody pending immediately even while paused.
	readCh := make(chan []string, 1)
	eng.OnRead(func(_ string, keys, _ []string) { readCh <- keys })
	eng.SetHooks(PerceptionHooks{
		ClockSpeed: func() float64 { return 0 },
		Played:     func(string) bool { return true },
	})
	if d := eng.DrainState("kazusa"); d != nil {
		t.Fatalf("expected nil when played, got %+v", d)
	}
	if ps := LoadPerceptionState(st, "kazusa"); len(ps.Pending) != 0 {
		t.Fatalf("expected pending cleared for player, got %+v", ps.Pending)
	}
	select {
	case ks := <-readCh:
		if len(ks) != 1 {
			t.Fatalf("expected 1 read key, got %+v", ks)
		}
	case <-time.After(time.Second):
		t.Fatal("expected read notification for player takeover")
	}

	// Busy scored non-onScreen text gets parked with ReviewAfterRun.
	eng.SetHooks(PerceptionHooks{ClockSpeed: func() float64 { return 1 }})
	eng.Started("kazusa", "run-1")
	eng.Receive("kazusa", PendingItem{ID: "g1", SessionKey: "agent:kazusa:chat:group:club", Sender: "bob", Text: "hello group", Timestamp: now})
	if d := eng.DrainState("kazusa"); d != nil {
		t.Fatalf("expected nil while busy parking scored group text, got %+v", d)
	}
	ps := LoadPerceptionState(st, "kazusa")
	if len(ps.Pending) != 1 || !ps.Pending[0].ReviewAfterRun || ps.Pending[0].Action != "QUEUE_NEXT" {
		t.Fatalf("expected parked ReviewAfterRun item, got %+v", ps.Pending)
	}

	// After run ends, still_following=TUNED_OUT removes unheard line and records decision.
	eng.Ended("kazusa", "run-1", false)
	eng.SetHooks(PerceptionHooks{
		ClockSpeed: func() float64 { return 1 },
		EvaluateDecision: func(_ context.Context, req DecisionRequest) DecisionResult {
			return DecisionResult{
				OK:      true,
				QuietIn: "chat:group:club",
				Answers: map[string]DecisionAnswer{
					"wake_decision":   {Type: "choice", Choice: "IGNORE"},
					"still_following": {Type: "choice", Choice: "TUNED_OUT"},
				},
			}
		},
	})
	_ = eng.DrainState("kazusa")
	if len(convs.tuned) != 1 || convs.tuned[0] != "chat:group:club" {
		t.Fatalf("expected TuneOut called on chat:group:club, got %+v", convs.tuned)
	}
	ps = LoadPerceptionState(st, "kazusa")
	if len(ps.Pending) != 0 || len(ps.TunedOut) != 1 {
		t.Fatalf("expected line dropped & tunedOut stored, got pending=%d tunedOut=%+v", len(ps.Pending), ps.TunedOut)
	}
	recs, err := decDB.Window(DecisionWindow{Limit: 5})
	if err != nil || len(recs) != 1 || recs[0].Record.TunedOut != "chat:group:club" {
		t.Fatalf("expected tunedOut decision recorded, got recs=%+v err=%v", recs, err)
	}
}

func TestHoldBackOwedCarryThoughtReserveAndRecover(t *testing.T) {
	now := int64(500_000)
	eng, st, _ := newTestEngine(t, &now)
	sp := &fakeSpeech{current: &CurrentSpeech{SessionKey: "agent:kazusa:chat:direct:bob", Medium: "typing"}}
	eng.AttachSpeech(sp)

	// HoldBackAt refuses to hold while owed timestamp is newer than spokeAt.
	ps := LoadPerceptionState(st, "kazusa")
	ps.LetGo["chat:direct:bob"] = LetGo{At: now - 10_000, Until: now + 60_000, Holds: 2}
	ps.Owed = map[string]int64{"chat:direct:bob": now - 5_000}
	_ = SavePerceptionState(st, "kazusa", ps)
	oldSpoke := now - 8_000
	if eng.HoldBackAt("kazusa", "agent:kazusa:chat:direct:bob", &oldSpoke) {
		t.Fatal("expected not held when owed is newer than spokeAt")
	}
	newSpoke := now - 1_000
	if !eng.HoldBackAt("kazusa", "agent:kazusa:chat:direct:bob", &newSpoke) {
		t.Fatal("expected held once owed was already answered")
	}

	// Carry -> Thinking -> Thought adopts carried delivery into brain context.
	ps = LoadPerceptionState(st, "kazusa")
	item := PendingItem{ID: "c1", SessionKey: "agent:kazusa:chat:direct:bob", Sender: "bob", Text: "wait", Timestamp: now}
	ps.Pending = []PendingItem{item}
	if !eng.Carry("kazusa", &ps, []PendingItem{item}, &Guidance{Names: []string{GuidanceLifecycle}, Text: "life"}) {
		t.Fatal("expected carry accepted")
	}
	_ = SavePerceptionState(st, "kazusa", ps)
	eng.Thinking("kazusa")
	eng.Thought("kazusa")
	ps = LoadPerceptionState(st, "kazusa")
	if len(ps.Carried) != 0 || len(ps.Pending) != 0 || len(ps.Guidance) != 1 || !strings.Contains(ps.BrainContext, "wait") {
		t.Fatalf("unexpected state after Thought: %+v", ps)
	}

	// Reserve on a silence item schedules NextSilenceLook.
	sil := PendingItem{ID: "sil0", SessionKey: "agent:kazusa:chat:direct:bob", Sender: "bob", Text: "hi?", Timestamp: now, Silence: &SilenceMeta{MessageID: "m0", Looks: 0, Since: now}}
	eng.Reserve("kazusa", &ps, []PendingItem{sil}, "followup")
	ps = LoadPerceptionState(st, "kazusa")
	if len(ps.Deliveries) != 1 || len(ps.Pending) != 1 || !ps.Pending[0].Foreseen {
		t.Fatalf("expected 1 delivery and 1 foreseen nextLook, got del=%d pending=%+v", len(ps.Deliveries), ps.Pending)
	}

	// Recover reconciles adopted delivery and clears Stopped.
	eng.SetHooks(PerceptionHooks{
		Adopted: func(d Delivery) (bool, error) { return true, nil },
	})
	eng.Recover()
	ps = LoadPerceptionState(st, "kazusa")
	if len(ps.Deliveries) != 0 || ps.Stopped || ps.CurrentRunID != "" {
		t.Fatalf("expected clean state after Recover adoption, got %+v", ps)
	}

	// CheckIn refuses while active task is still running.
	eng.SetHooks(PerceptionHooks{
		TaskLookup: func(string) *ActiveTaskRef {
			return &ActiveTaskRef{ID: "t1", EndAt: time.UnixMilli(now + 60_000).UTC().Format(time.RFC3339)}
		},
	})
	if eng.CheckIn("kazusa") {
		t.Fatal("expected CheckIn false while task is still running")
	}
}
