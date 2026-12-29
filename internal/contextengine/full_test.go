package contextengine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestContextEngineFullHelpersSettingsAndSkills(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	if got := FormatClock(now-60_000, now); got != "11:59" {
		t.Fatalf("expected 11:59 same-day clock, got %q", got)
	}
	if got := FormatDayFrom("2026-12-29", now); got != "tomorrow" {
		t.Fatalf("expected tomorrow, got %q", got)
	}
	if got := FormatSessionHeader("agent:kazusa:chat:direct:bob"); got != "chat:direct:bob" {
		t.Fatalf("unexpected header: %q", got)
	}
	if got := LedgerCutoff(now, 16, 4); got%int64(4*3_600_000) != 0 {
		t.Fatalf("expected 4h grid-aligned cutoff, got %d", got)
	}

	names := NamesOf("kazusa", "Kyouyama Kazusa", "", []string{"Kazu"})
	if !AddressesThem("Hey Kyouyama!", "group", 4, names) || AddressesThem("hi Ann", "group", 4, []string{"An"}) {
		t.Fatal("unexpected AddressesThem matching")
	}

	idPart, soulPart := SplitCharacterCard("# Kazusa\nIntro\n\n## Voice\nDry")
	if !strings.Contains(idPart, "Intro") || !strings.HasPrefix(soulPart, "## Voice") {
		t.Fatalf("unexpected split: id=%q soul=%q", idPart, soulPart)
	}

	recs := []RecordLine{
		{SessionKey: "agent:kazusa:chat:direct:bob", Timestamp: now - 30*60_000, Sender: "bob", Text: "first"},
		{SessionKey: "agent:kazusa:chat:direct:bob", Timestamp: now - 29*60_000, Sender: "kazusa", Text: "second"},
	}
	rendered, from := RenderLedgerRecords(recs, now, now-3_600_000, 500, 0.75, nil, 0, nil)
	if from == nil || !strings.Contains(rendered, "first") || !strings.Contains(rendered, "(you): second") {
		t.Fatalf("unexpected rendered ledger:\n%s", rendered)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "ce.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	ss := NewSettingsStore(st)
	slots := perception.NewBrainSlots(nil)
	mux := http.NewServeMux()
	RegisterSettingsHTTP(mux, ss, DefaultConfigToSettings(DefaultConfig()), slots, func(id string) bool { return id == "kazusa" })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/context/settings/save", strings.NewReader(`{"overrides":{"maxConcurrentBrains":8}}`)))
	if rec.Code != 200 || slots.Limit(16) != 8 {
		t.Fatalf("settings save failed: %d %s limit=%d", rec.Code, rec.Body.String(), slots.Limit(16))
	}

	// Skill loader precedence: workspace > world > defaults.
	ws := t.TempDir()
	worldDir := t.TempDir()
	defDir := t.TempDir()
	writeSkill := func(root, body string) {
		p := filepath.Join(root, "perception", "SKILL.md")
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("---\nname: perception\n---\n\n"+body+"\n"), 0o644)
	}
	writeSkill(defDir, "default body")
	writeSkill(worldDir, "world body")
	sl := NewSkillLoader(worldDir, defDir, func(string) string { return ws })
	got, err := sl.Load("perception", "kazusa")
	if err != nil || strings.TrimSpace(got.Body) != "world body" {
		t.Fatalf("expected world skill override, got %+v err=%v", got, err)
	}
}

func DefaultConfigToSettings(c Config) ContextSettings {
	return ContextSettings{
		MaxContextTokens: c.MaxContextTokens, OnYourMindTokens: 1500, PeopleLimit: 24,
		PlacesLimit: 24, MaxConcurrentBrains: 16, AnswerPlayersFirst: true,
	}
}
