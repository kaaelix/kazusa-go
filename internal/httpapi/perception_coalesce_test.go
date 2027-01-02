package httpapi

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWave1TurnSchedulerCrossChatAndRefCount(t *testing.T) {
	var mu sync.Mutex
	var flushes [][]queuedStimulus
	ts := newTurnScheduler(func(batch []queuedStimulus) {
		mu.Lock()
		flushes = append(flushes, batch)
		mu.Unlock()
	})
	ts.midTurnDelay = 20 * time.Millisecond

	// Overlapping markStart/markEnd must keep active until the final markEnd.
	ts.markStart("alice")
	ts.markStart("alice")
	ts.markEnd("alice")
	if !ts.isTurnActive("alice") {
		t.Fatal("expected alice to remain active while ref-count > 0")
	}

	// Cross-chat mid-turn stimuli must NOT merge into one batch.
	ts.enqueue(queuedStimulus{charID: "alice", chatID: "direct:bob", deliveryIDs: []string{"m1"}, text: "hi"}, 10*time.Millisecond)
	ts.enqueue(queuedStimulus{charID: "alice", chatID: "group:club", deliveryIDs: []string{"m2"}, text: "yo"}, 10*time.Millisecond)
	ts.markEnd("alice")
	if ts.isTurnActive("alice") {
		t.Fatal("expected alice inactive after balanced markEnd")
	}
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(flushes) != 2 {
		t.Fatalf("expected 2 separate per-chat flushes, got %d (%+v)", len(flushes), flushes)
	}
	if flushes[0][0].chatID != "direct:bob" || flushes[1][0].chatID != "group:club" {
		t.Fatalf("unexpected flush order/chats: %s, %s", flushes[0][0].chatID, flushes[1][0].chatID)
	}
}

func TestWave1PausedBatchRetainedInDeferredStimuli(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "w1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "natsu", Name: "Natsu"})

	w := sim.NewWorld(st)
	clk, err := clock.New(clock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clk.Close() })
	_, _ = clk.SetSpeed(0) // paused
	srv := NewServer(config.Config{DataDir: dir}, st, w, nil, nil, nil, nil, nil, nil, nil, "", "")
	srv.clk = clk

	srv.processCoalescedBatch([]queuedStimulus{{
		charID:      "natsu",
		chatID:      "direct:yoshimi",
		sessionKey:  "agent:natsu:chat:direct:yoshimi",
		deliveryIDs: []string{"d1"},
		senderID:    "yoshimi",
		senderName:  "Yoshimi",
		text:        "are you there?",
		simMS:       1_798_500_000_000,
		judged:      true,
	}})

	var saved []persistedDeferredStimulus
	if !st.GetAgentJSON("natsu", "deferred_stimuli", &saved) || len(saved) != 1 {
		t.Fatalf("expected paused batch saved in deferred_stimuli, got %+v", saved)
	}
	if !saved[0].Judged || saved[0].Text != "are you there?" {
		t.Fatalf("unexpected saved deferred stimulus: %+v", saved[0])
	}
}

func TestWave1RegisterHooksAndCoreInvariants(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "w1h.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice"})

	now := int64(1_798_500_000_000)
	slots := perception.NewBrainSlots(nil)
	perc := perception.NewPerceptionEngine(perception.DefaultConfig(), st, nil, slots, nil, func() int64 { return now })
	cont := perception.NewContinuations()
	w := sim.NewWorld(st)
	srv := NewServer(config.Config{DataDir: dir}, st, w, nil, nil, nil, nil, nil, nil, nil, "", "")
	srv.AttachPhase1Engines(nil, nil, nil, perc)
	srv.cont = cont
	_ = srv.Handler()

	// 1. HookBeforeAgentRun blocks mismatched agent:<id>:brain and allows cron.
	evWrong := &runtime.HookEvent{AgentID: "alice", RunID: "r1", Meta: map[string]any{"sessionKey": "agent:bob:brain"}}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeAgentRun, evWrong)
	if !evWrong.Cancel {
		t.Fatal("expected mismatched agent brain sessionKey to be blocked")
	}
	evCron := &runtime.HookEvent{AgentID: "alice", RunID: "r2", Meta: map[string]any{"trigger": "cron", "sessionKey": "agent:alice:tasks"}}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeAgentRun, evCron)
	if evCron.Cancel {
		t.Fatal("expected cron trigger to be exempted from brain sessionKey block")
	}

	// 2. HookBeforeDispatch routes chat: dispatches into perception.Receive and cancels unmanaged reply.
	evDisp := &runtime.HookEvent{
		AgentID: "alice", RunID: "disp-1", SimTimeMS: now, Prompt: "hello",
		Meta: map[string]any{"sessionKey": "agent:alice:chat:direct:bob", "messageId": "m-disp-1"},
	}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeDispatch, evDisp)
	if !evDisp.Cancel {
		t.Fatal("expected chat: dispatch to be claimed (Cancel=true)")
	}
	ps := perception.LoadPerceptionState(st, "alice")
	if len(ps.Pending) != 1 || ps.Pending[0].Sender != "bob" {
		t.Fatalf("expected direct peer 'bob' routed to perception pending, got %+v", ps.Pending)
	}

	// 3. Deadline uses deterministic ID and deduplicates repeats for the same ended task.
	endISO := time.UnixMilli(now - 1000).UTC().Format(time.RFC3339)
	perc.Deadline("alice", "task-1", endISO, "done")
	perc.Deadline("alice", "task-1", endISO, "done")
	ps = perception.LoadPerceptionState(st, "alice")
	deadCount := 0
	for _, it := range ps.Pending {
		if it.Deadline != nil {
			deadCount++
		}
	}
	if deadCount != 1 {
		t.Fatalf("expected deterministic Deadline dedup (1 item), got %d", deadCount)
	}

	// 4. InCustody must NOT include historical ReadKeys.
	ps.ReadKeys = []string{"hist-key"}
	if perception.InCustody(ps)["hist-key"] {
		t.Fatal("InCustody must exclude historical ReadKeys")
	}

	// 5. BrainSlots tie-breaking is FIFO.
	fifo := perception.NewBrainSlots(func() float64 { return 100 })
	var got []string
	fifo.Acquire("hold", 1, nil, 0)
	fifo.Acquire("first", 1, func() { got = append(got, "first") }, 0)
	fifo.Acquire("second", 1, func() { got = append(got, "second") }, 0)
	fifo.Release("hold", 1)
	if len(got) != 1 || got[0] != "first" {
		t.Fatalf("expected FIFO tie-break 'first', got %v", got)
	}

	// 6. JournalKey formats large float64 SimTime without scientific notation.
	jk := core.JournalKey(core.JournalIdentity{SimTime: 1798500000000, Kind: "test", Actors: []string{"alice"}})
	if !strings.Contains(jk, ":1798500000000:") {
		t.Fatalf("expected decimal SimTime in JournalKey, got %q", jk)
	}

	// 7. WithFailure preserves failure before a live trailing turn.
	turns := []perception.BrainTurn{
		{ID: "run-old", At: 100, Calls: []perception.BrainCall{}},
		{ID: "run-live", At: 200, Run: &perception.BrainRunView{Phase: "thinking"}},
	}
	out := perception.WithFailure(turns, &perception.RunFailure{RunID: "run-old", Error: "boom", At: 150})
	if out[0].Failure == nil || out[0].Error != "boom" || out[1].Run == nil {
		t.Fatalf("expected failure attached to run-old before live turn, got %+v", out)
	}

	// 8. HookAgentEnd continue_work ALWAYS consumes note (`perception/register.ts:487,518`),
	// skipping re-queue on cancelled/failed runs and enqueuing with Resume=true on clean runs.
	cont.Request("alice", "finish notes", 3)
	srv.rt.Bus.Emit(context.Background(), runtime.HookAgentEnd, &runtime.HookEvent{AgentID: "alice", RunID: "r-cancel", Cancel: true, SimTimeMS: now})
	if _, ok := cont.Take("alice"); ok {
		t.Fatal("expected cancelled run to consume stale continuation without leaving it armed")
	}
	cont.Request("alice", "finish notes", 3)
	srv.rt.Bus.Emit(context.Background(), runtime.HookAgentEnd, &runtime.HookEvent{AgentID: "alice", RunID: "r-ok", SimTimeMS: now})
	time.Sleep(50 * time.Millisecond)
	ps = perception.LoadPerceptionState(st, "alice")
	foundResume := false
	for _, it := range ps.Pending {
		if it.Idle && it.Resume {
			foundResume = true
			break
		}
	}
	if !foundResume {
		t.Fatalf("expected continue_work pending item with Resume=true, got %+v", ps.Pending)
	}
}
