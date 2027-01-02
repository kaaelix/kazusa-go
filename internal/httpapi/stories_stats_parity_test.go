package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/stories"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func TestWave8StoriesAndJudgmentParity(t *testing.T) {
	// Empty stories.characters element rejected.
	var cf stories.CharactersFilter
	if err := json.Unmarshal([]byte(`["alice",""]`), &cf); err == nil {
		t.Fatal("expected empty character id in stories.characters to fail")
	}

	// judgment.go rejects missing rubricVersion and validates questions even when len(stories) == 0.
	_, _, err := stories.QuestionsAbout(nil, nil, "Kazusa", contextengine.SkillDocument{
		Frontmatter: &contextengine.SkillFrontmatter{
			Metadata: map[string]any{},
			Rubric: map[string]any{
				"instructions": "Rate it.",
				"belongs":      "Does it belong?",
				"questions":    map[string]any{"vivid": map[string]any{"description": "d", "levels": []any{"1"}}},
			},
		},
	})
	if err == nil {
		t.Fatal("expected QuestionsAbout to reject missing rubricVersion")
	}
	_, _, err = stories.QuestionsAbout(nil, nil, "Kazusa", contextengine.SkillDocument{
		Frontmatter: &contextengine.SkillFrontmatter{
			Metadata: map[string]any{"rubricVersion": "2"},
			Rubric: map[string]any{
				"instructions": "Rate it.",
				"belongs":      "Does it belong?",
				"questions":    map[string]any{"vivid": map[string]any{"description": "d", "levels": []any{"1", "2", "3", "4", "5"}}},
			},
		},
	})
	if err == nil {
		t.Fatal("expected QuestionsAbout to validate all 6 questions even with 0 stories")
	}

	// TakenPartIn keeps only in-person/own stretches and uses UTF-16 lengths cleanly.
	lines := []stories.Line{
		{Sequence: 1, ChatID: "direct:bob", At: 1000, Own: false, Text: "あいうえお"},
		{Sequence: 2, ChatID: "direct:carol", At: 2000, Own: true, Text: "hi"},
	}
	kept := stories.TakenPartIn(lines)
	if len(kept) != 1 || kept[0].Sequence != 2 {
		t.Fatalf("unexpected TakenPartIn result: %+v", kept)
	}
}

func TestWave8DesiresAndStatsParity(t *testing.T) {
	// Default catalog carries full two-sentence descriptions.
	dCfg := desires.DefaultConfig()
	if !strings.Contains(dCfg.Catalog[0].Description, "Full is wide awake") {
		t.Fatalf("expected full default desire description, got %q", dCfg.Catalog[0].Description)
	}

	// ValidateConfig rejects NaN and Inf.
	bad := desires.DefaultConfig()
	bad.Catalog[0].Drain = math.Inf(1)
	if err := desires.ValidateConfig(bad); err == nil {
		t.Fatal("expected ValidateConfig error for +Inf drain")
	}
	bad2 := desires.DefaultConfig()
	bad2.States[1].Level = math.NaN()
	if err := desires.ValidateConfig(bad2); err == nil {
		t.Fatal("expected ValidateConfig error for NaN level")
	}

	// Stats ValidateCatalog, StatMoved strictness, CoerceStat clamping.
	numDef := stats.StatDef{
		Name: "trust", Description: "Trust level", On: "pair", Kind: "number",
		ChangedBy: "reviewed", Shown: "self", Min: 0, Max: 10, Initial: 5.0,
	}
	if err := stats.ValidateCatalog([]stats.StatDef{numDef}); err != nil {
		t.Fatalf("expected valid catalog, got %v", err)
	}
	if _, ok := stats.StatMoved(numDef, 5.0, "NaN"); ok {
		t.Fatal("StatMoved must reject NaN")
	}
	if _, ok := stats.StatMoved(numDef, 5.0, "0x1p2"); ok {
		t.Fatal("StatMoved must reject hex floats")
	}
	if v, ok := stats.CoerceStat(numDef, 99.0); !ok || v != 10.0 {
		t.Fatalf("expected CoerceStat clamp to 10.0, got %v (%v)", v, ok)
	}
	choiceDef := stats.StatDef{
		Name: "mood", Description: "Mood", On: "character", Kind: "choice",
		ChangedBy: "character", Shown: "self", Initial: "calm",
		Values: []stats.ChoiceValue{{Name: "calm"}, {Name: "happy"}},
	}
	if _, ok := stats.StatMoved(choiceDef, "calm", "CALM"); ok {
		t.Fatal("StatMoved choice must be case-sensitive")
	}
	if _, ok := stats.StatMoved(choiceDef, "calm", 123); ok {
		t.Fatal("StatMoved choice must reject non-string")
	}

	// POST /kazusa/stats/catalog rejects missing base/catalog with 400.
	mux := http.NewServeMux()
	stats.RegisterHTTP(mux, stats.HTTPDeps{
		Catalog:     func() []stats.StatDef { return nil },
		SaveCatalog: func(_ []stats.StatDef, _ string) error { return nil },
		SetValue:    func(_, _, _ string, _ any, _ string) error { return nil },
	})
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("POST", "/kazusa/stats/catalog", bytes.NewBufferString(`{"catalog":[]}`)))
	if rr.Code != 400 {
		t.Fatalf("expected 400 when base omitted, got %d (%s)", rr.Code, rr.Body.String())
	}
	rr2 := httptest.NewRecorder()
	mux.ServeHTTP(rr2, httptest.NewRequest("POST", "/kazusa/stats/catalog", bytes.NewBufferString(`{"base":"abc"}`)))
	if rr2.Code != 400 {
		t.Fatalf("expected 400 when catalog omitted, got %d (%s)", rr2.Code, rr2.Body.String())
	}

	// towardThem filters self, duplicates, user:*, guest:*, and unknown ids.
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob"})
	srv := &Server{cfg: config.Config{DataDir: t.TempDir()}, store: st}
	filtered := srv.towardThem("alice", []string{"alice", "bob", "bob", "user:bob", "guest:g1", "nobody"})
	if len(filtered) != 1 || filtered[0] != "bob" {
		t.Fatalf("unexpected towardThem output: %+v", filtered)
	}
}

func TestWave8TaskmanStageClockAndSimParity(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()

	// DropNote writes [] (not null) when removing last note.
	_ = taskman.KeepNote(st, "alice", "t1", taskman.TurnNote{RunID: "r1", AtMS: 1000, Text: "note"})
	if err := taskman.DropNote(st, "alice", "r1"); err != nil {
		t.Fatal(err)
	}
	if notes := taskman.NotesOf(st, "alice", "t1"); notes == nil || len(notes) != 0 {
		t.Fatalf("expected non-nil empty notes slice, got %#v", notes)
	}

	// Cross-day task end includes date in message.
	now := time.Date(2026, 12, 1, 23, 55, 0, 0, time.UTC).UnixMilli()
	res := taskman.ExecuteStartTask(taskman.StartTaskParams{
		Type:        taskman.CatMisc,
		Description: "sleeping",
		Duration:    20,
	}, taskman.ToolExecContext{
		AgentID: "alice",
		SimTime: func() int64 { return now },
	})
	if !res.Success || !strings.Contains(res.Message, "2026-12-02") {
		t.Fatalf("expected cross-day end date in start_task message, got %q", res.Message)
	}

	// Stage enforces 1 character per person and returns non-nil empty slices.
	stg := stage.NewManager(st)
	if stg.Players() == nil || stg.Onstage(nil) == nil || stg.Simulated(nil) == nil {
		t.Fatal("expected non-nil slices from stage manager")
	}
	if err := stg.PlayAsPlayer("alice", "p1", "Player", 100, false); err != nil {
		t.Fatal(err)
	}
	if err := stg.PlayAsPlayer("bob", "p1", "Player", 101, false); err == nil {
		t.Fatal("expected error when same person claims second character")
	}

	// Clock supports InitialTime=0 and rejects POST /kazusa/clock missing speed with 400.
	clk, err := clock.New(clock.Options{InitialTime: 0, HasInitialTime: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := clk.Now().SimTime; got < 0 || got > 5000 {
		t.Fatalf("expected epoch-0 clock near 0, got %d", got)
	}
	cmux := http.NewServeMux()
	clk.RegisterHTTP(cmux, nil)
	rr := httptest.NewRecorder()
	cmux.ServeHTTP(rr, httptest.NewRequest("POST", "/kazusa/clock", bytes.NewBufferString(`{"action":"set_speed"}`)))
	if rr.Code != 400 {
		t.Fatalf("expected 400 when speed omitted in set_speed, got %d (%s)", rr.Code, rr.Body.String())
	}

	// SleepSim does not busy-spin if release closes while speed > 0.
	rel := make(chan struct{})
	close(rel)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = clock.SleepSim(ctx, clk, 60_000, rel, nil, 10*time.Millisecond)
	if err != context.DeadlineExceeded {
		t.Fatalf("expected DeadlineExceeded without spinning/early return, got %v", err)
	}

	// sim.World allows speed=0 and double unsubscribe does not panic.
	w := sim.NewWorld(st)
	zero := 0.0
	running := true
	w.SetClock(&running, &zero)
	_, sp, _ := w.State()
	if sp != 0 {
		t.Fatalf("expected sim.World speed 0, got %v", sp)
	}
	_, unsub := w.Subscribe()
	unsub()
	unsub() // must not panic
}
