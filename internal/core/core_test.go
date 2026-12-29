package core_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

func TestCoreHelpers(t *testing.T) {
	if got := core.PersonLabel("Kazusa", "kazusa"); got != "Kazusa `kazusa`" {
		t.Fatalf("unexpected label: %q", got)
	}
	if got := core.PersonLabel("kazusa", "kazusa"); got != "`kazusa`" {
		t.Fatalf("unexpected self label: %q", got)
	}

	dl := core.DeadlineContext(context.Background(), 20*time.Millisecond)
	defer dl.Dispose()
	<-dl.Ctx.Done()
	if !dl.TimedOut() {
		t.Fatal("expected deadline timeout")
	}

	lt := core.NewLifetime()
	lt.NoteShutdown("test")
	if lt.Context().Err() == nil {
		t.Fatal("expected aborted lifetime")
	}
	lt.Begin()
	if lt.Context().Err() != nil {
		t.Fatal("expected fresh lifetime after Begin")
	}

	if !core.IsUser("user:sensei") || !core.IsGuest("guest:discord-123") || !core.IsOutsider("user:sensei") {
		t.Fatal("identity checks failed")
	}
	if !core.InvolvesUser([]string{"kazusa"}, map[string]any{"lines": []any{map[string]any{"sender": "user:sensei"}}}) {
		t.Fatal("expected InvolvesUser true")
	}

	us := core.NewUserSettingsStore()
	us.Set("user:a", core.UserSettings{Discord: &core.LinkedAccount{ID: "d1", Name: "A", LinkedAt: 10}})
	if uid, ok := us.ByDiscord("d1"); !ok || uid != "user:a" {
		t.Fatalf("ByDiscord failed: %q %v", uid, ok)
	}
	us.Set("user:a", core.UserSettings{})
	if _, ok := us.ByDiscord("d1"); ok {
		t.Fatal("expected empty UserSettings to remove record")
	}

	dir := t.TempDir()
	p := filepath.Join(dir, ".state", "kazusa", "access.json")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(`{"members":[{"id":"abc","role":"play"},{"id":"xyz","role":"watch"}]}`), 0o644)
	if !core.MayPlay(dir, "user:invited-abc") || core.MayPlay(dir, "user:invited-xyz") {
		t.Fatal("MayPlay check failed")
	}
}

func TestSkillTextMtimeCache(t *testing.T) {
	core.ClearSkillCaches()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "kazusa-tools")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(p, []byte("---\nname: kazusa-tools\n---\n\n## speak\nVersion one.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := core.SkillText{CandidateRoots: func() []string { return []string{dir} }}
	v1, ok, err := st.Maybe("kazusa-tools#speak", nil)
	if err != nil || !ok || v1 != "Version one." {
		t.Fatalf("unexpected first read: ok=%v err=%v v=%q", ok, err, v1)
	}
	// Update file with different size -> cache must automatically invalidate.
	if err := os.WriteFile(p, []byte("---\nname: kazusa-tools\n---\n\n## speak\nVersion two updated.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2, ok, err := st.Maybe("kazusa-tools#speak", nil)
	if err != nil || !ok || v2 != "Version two updated." {
		t.Fatalf("expected cache invalidation on edit: ok=%v err=%v v=%q", ok, err, v2)
	}
}
