package schale

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSettingsAndMinutes(t *testing.T) {
	cfg, err := ParseSettings(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DaysAhead != 3 || len(cfg.Shifts) != 3 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if m, err := ParseMinutes("06:30"); err != nil || m != 390 {
		t.Fatalf("expected 390, got %d err=%v", m, err)
	}
	if _, err := ParseSettings(&Settings{Chat: "bad-chat"}); err == nil {
		t.Fatal("expected invalid chat address error")
	}
	if _, err := ParseSettings(&Settings{Shifts: []ShiftDef{
		{Key: "a", Label: "A", Start: "10:00", End: "12:00"},
		{Key: "b", Label: "B", Start: "11:00", End: "13:00"},
	}}); err == nil {
		t.Fatal("expected overlapping shift error")
	}
}

func TestExtendPlanUpsertClearAndAnnounce(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "shared", "schale"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "workspaces", "kazusa-kyouyama"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "workspaces", "natsu-yutori"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "shared", "schale", "roster.csv"), []byte(
		"id,name,weight\nkazusa-kyouyama,Kazusa Kyouyama,0.5\nnatsu-yutori,Natsu Yutori,0.5\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "workspaces", "kazusa-kyouyama", "MEMORY.md"), []byte("# Memory\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "workspaces", "natsu-yutori", "MEMORY.md"), []byte("# Memory\n"), 0o644)

	// Upsert & ClearAssignments round-trip.
	sh := DefaultShiftDefs[0]
	updated := UpsertShift("# Memory\n", "2026-12-28", sh, "chat:group:schale")
	if !strings.Contains(updated, "[HARD_BLOCK] 06:00-11:00") || !strings.Contains(updated, "chat:group:schale") {
		t.Fatalf("unexpected UpsertShift output: %s", updated)
	}
	cleared := ClearAssignments(updated, []string{"2026-12-28"})
	if strings.Contains(cleared, "[HARD_BLOCK]") {
		t.Fatalf("expected ClearAssignments to remove HARD_BLOCK: %s", cleared)
	}

	// Real Announce in temp world (writes plan.json, MEMORY.md, and schale_roster.md).
	res, err := Announce(AnnounceOptions{
		WorldDir: dir,
		Today:    "2026-12-28",
		DryRun:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Shifts != 12 || !res.Roster || res.Changed == 0 {
		t.Fatalf("unexpected Announce result: %+v", res)
	}
	// Second run must be idempotent (0 changes, roster=false).
	res2, err := Announce(AnnounceOptions{
		WorldDir: dir,
		Today:    "2026-12-28",
		DryRun:   false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Changed != 0 || res2.Roster {
		t.Fatalf("expected idempotent 2nd announce, got %+v", res2)
	}
	page, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(RosterPageRelPath)))
	if err != nil || !strings.Contains(string(page), "# SCHALE Duty Roster") || !strings.Contains(string(page), "Today, Mon, Dec 28") {
		t.Fatalf("unexpected roster page: err=%v content=%s", err, string(page))
	}
	if cmdOut, ok := FormatCommandOutput(dir, 1798448400000, 0); !ok || !strings.Contains(cmdOut, "On duty now") {
		t.Fatalf("unexpected FormatCommandOutput: ok=%v out=%s", ok, cmdOut)
	}
}
