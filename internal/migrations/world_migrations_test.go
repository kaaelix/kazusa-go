package migrations

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestPlayAsAndAronaInWorldMigrations(t *testing.T) {
	wiki := t.TempDir()
	_ = os.MkdirAll(filepath.Join(wiki, "characters"), 0o755)
	_ = os.WriteFile(
		filepath.Join(wiki, "characters", "sensei.md"),
		[]byte("---\ncharacter_id: user:sensei\npeer_id: user:sensei\n---\nSee [[user:sensei|Sensei]].\n"),
		0o644,
	)

	stats := map[string]StatToward{"alice": {"user:sensei": {"trust": "warm"}}}
	locs := map[string]LocPos{"user:sensei": {PlaceID: "office", Since: 10}}
	fam := map[string]memory.FamiliarityRecord{
		"alice": {"user:sensei": {Recent: []int64{100}, Count: 1, First: 100, Since: 100}},
	}
	played := ""
	m := PlayAsMigration(PlayAsDeps{
		OperatorID:  "user:sensei",
		WorldWiki:   wiki,
		IsAgent:     func(id string) bool { return id == "sensei" },
		Stats:       stats,
		Locations:   locs,
		Familiarity: fam,
		Play:        func(id string) error { played = id; return nil },
	})
	did, err := m.Run()
	if err != nil || played != "sensei" || !strings.Contains(did, "user:sensei is sensei") {
		t.Fatalf("unexpected play-as result: did=%q played=%q err=%v", did, played, err)
	}
	if _, ok := stats["alice"]["sensei"]; !ok || locs["sensei"].PlaceID != "office" || fam["alice"]["sensei"].Count != 1 {
		t.Fatalf("state not moved: stats=%+v locs=%+v fam=%+v", stats, locs, fam)
	}
	updated, _ := os.ReadFile(filepath.Join(wiki, "characters", "sensei.md"))
	if strings.Contains(string(updated), "user:sensei") || !strings.Contains(string(updated), "[[sensei|Sensei]]") {
		t.Fatalf("wiki not rewritten:\n%s", updated)
	}

	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "IDENTITY.md"), []byte("old"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "SOUL.md"), []byte("old"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "keep.md"), []byte("keep"), 0o644)
	am := AronaInWorldMigration(AronaInWorldDeps{
		Face:        func() string { return "arona" },
		WorkspaceOf: func(string) string { return ws },
		HasPage:     func(string) bool { return true },
		KeepModel:   func(string) (bool, error) { return true, nil },
	})
	did2, err := am.Run()
	if err != nil || !strings.Contains(did2, "IDENTITY.md") || !strings.Contains(did2, "the console keeps their model") {
		t.Fatalf("unexpected arona migration: %q %v", did2, err)
	}
	if _, err := os.Stat(filepath.Join(ws, "IDENTITY.md")); err == nil {
		t.Fatalf("expected IDENTITY.md removed")
	}
	if _, err := os.Stat(filepath.Join(ws, "keep.md")); err != nil {
		t.Fatalf("expected keep.md preserved")
	}
}
