package memory_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

type memSleepStore struct {
	data map[string]memory.SleepStateRecord
}

func (m *memSleepStore) Lookup(id string) (memory.SleepStateRecord, bool) {
	v, ok := m.data[id]
	return v, ok
}

func (m *memSleepStore) Register(id string, st memory.SleepStateRecord) error {
	m.data[id] = st
	return nil
}

func TestSleepServiceFullLifecycle(t *testing.T) {
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "MEMORY.md"), []byte("# Kazusa\n\n## Plans recorded for 2026-12-01\n\n- Old plan\n"), 0o644)
	store := &memSleepStore{data: map[string]memory.SleepStateRecord{}}
	var recorded *memory.SleepEvent

	svc := memory.NewSleepService(memory.SleepDeps{
		Enabled:      true,
		NotesPerPage: 2,
		Now:          func() int64 { return 1796169600000 }, // 2026-12-02T00:00:00Z -> day=2026-12-01, wakeDay=2026-12-02
		WorkspaceOf:  func(string) string { return ws },
		Store:        store,
		Subject: func(_, about string) memory.Subject {
			return memory.Subject{ID: "yoshimi", Kind: "person", Name: "Yoshimi"}
		},
		Record: func(_ string, ev memory.SleepEvent, _ string) error {
			cp := ev
			recorded = &cp
			return nil
		},
	})

	svc.BeginManualNight("kazusa", false)
	svc.RunStarted("kazusa")

	// Reflect on person creates page
	if _, err := svc.Reflect("kazusa", memory.SleepReflection{About: "yoshimi", Add: "Shared strawberry shortcake.", Summary: "Clubmate"}); err != nil {
		t.Fatal(err)
	}
	// Reflect on today writes day diary
	if _, err := svc.Reflect("kazusa", memory.SleepReflection{About: "today", View: "A calm day.", Dream: "Floating cakes"}); err != nil {
		t.Fatal(err)
	}
	// Reflect on me updates MEMORY.md
	if _, err := svc.Reflect("kazusa", memory.SleepReflection{About: "me", View: "Feeling peaceful."}); err != nil {
		t.Fatal(err)
	}
	svc.RunEnded("kazusa")

	if recorded == nil || recorded.Dream != "Floating cakes" {
		t.Fatalf("expected recorded sleep event with dream, got %+v", recorded)
	}
	runs := svc.Runs("kazusa")
	if len(runs) != 1 {
		t.Fatalf("expected 1 saved run, got %d", len(runs))
	}
	raw, _ := os.ReadFile(filepath.Join(ws, "wiki", "characters", "yoshimi.md"))
	if !strings.Contains(string(raw), "Shared strawberry shortcake.") {
		t.Fatalf("expected yoshimi page written:\n%s", string(raw))
	}

	// Restore rolls back created page
	ok, err := svc.Restore("kazusa", runs[0].ID)
	if err != nil || !ok {
		t.Fatalf("restore failed: ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "wiki", "characters", "yoshimi.md")); err == nil {
		t.Fatal("expected yoshimi.md removed after restore")
	}
	_ = markdown.Page{}
}
