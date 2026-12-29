package taskman

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestTaskmanFullNotesWakesAndSupervisor(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC).UnixMilli()
	var stored *TaskLease
	var ledgerText string
	var ledgerKind string

	ctx := ToolExecContext{
		AgentID: "kazusa",
		Lookup:  func(string) *TaskLease { return stored },
		Save:    func(_ string, l TaskLease) error { cp := l; stored = &cp; return nil },
		SimTime: func() int64 { return now },
		AppendEntry: func(msg string, _ int64, kind string, _ map[string]any) error {
			ledgerText = msg
			ledgerKind = kind
			return nil
		},
	}

	// Refused extension writes nothing.
	ctx.Prepare = func(TaskTransition) ([]PreparedTaskCommit, error) {
		return nil, errors.New("not allowed")
	}
	if res := ExecuteStartTask(StartTaskParams{Type: CatStudying, Description: "math", Duration: 30}, ctx); res.Success || stored != nil {
		t.Fatalf("expected refused start with nothing saved, got %+v stored=%+v", res, stored)
	}

	// Successful start + delay (empty ledger text for delay).
	ctx.Prepare = nil
	res := ExecuteStartTask(StartTaskParams{Type: CatStudying, Description: "math", Duration: 30}, ctx)
	if !res.Success || stored == nil || ledgerKind != "task.started" || !strings.Contains(ledgerText, "math") {
		t.Fatalf("unexpected start result: %+v ledger=%q", res, ledgerText)
	}
	dres := ExecuteDelayTask(DelayTaskParams{MinutesLeft: 45, HasEstimate: true, Reason: "more exercises"}, ctx)
	if !dres.Success || ledgerKind != "task.delayed" || ledgerText != "" || !strings.Contains(dres.Message, "more exercises.") {
		t.Fatalf("unexpected delay result: %+v ledger=%q", dres, ledgerText)
	}

	// Persistent turn notes.
	st, err := store.Open(filepath.Join(t.TempDir(), "tm.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = KeepNote(st, "kazusa", "t1", TurnNote{RunID: "r1", AtMS: now, Text: "note 1"})
	_ = KeepNote(st, "kazusa", "t1", TurnNote{RunID: "r1", AtMS: now + 1, Text: "note 1 updated"})
	if got := NotesOf(st, "kazusa", "t1"); len(got) != 1 || got[0].Text != "note 1 updated" {
		t.Fatalf("expected replaced note, got %+v", got)
	}
	_ = DropNote(st, "kazusa", "r1")
	if got := NotesOf(st, "kazusa", "t1"); len(got) != 0 {
		t.Fatalf("expected note dropped, got %+v", got)
	}

	// WakeSchedule fires soonest task end.
	wokeCh := make(chan string, 1)
	curSim := now
	ws := NewWakeSchedule(func() int64 { return curSim }, func() float64 { return 1000 }, func(id string) { wokeCh <- id }, 100)
	defer ws.Close()
	soon := now
	ws.Set("kazusa", &soon)
	select {
	case id := <-wokeCh:
		if id != "kazusa" {
			t.Fatalf("expected kazusa woken, got %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("expected WakeSchedule callback")
	}

	// Supervisor skips thinking & active tasks.
	var woken []string
	got := RunSupervisorTick(IdleSupervisorDeps{
		Cast:             []string{"a", "b", "c"},
		ClockSpeed:       func() float64 { return 1 },
		SimTime:          func() int64 { return now },
		IsThinking:       func(id string) bool { return id == "a" },
		LookupTask:       func(id string) *TaskLease { if id == "b" { return stored }; return nil },
		IdleWake:         func(id string) { woken = append(woken, id) },
		MaxAgentsPerTick: 2,
	})
	if len(got) != 1 || got[0] != "c" || len(woken) != 1 {
		t.Fatalf("expected only idle agent c woken, got %+v", got)
	}
}
