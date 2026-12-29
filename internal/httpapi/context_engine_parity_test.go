package httpapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func TestAssembleKazusaContextMatchesRef100Percent(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "shared", "wiki")
	skillsDir := filepath.Join(dir, "shared", "skills")
	wsDir := filepath.Join(dir, "workspaces")
	if err := os.MkdirAll(filepath.Join(wikiDir, "characters"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "roleplay-conventions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "kazusa-deliveries"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "alice"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(skillsDir, "roleplay-conventions", "SKILL.md"), []byte("---\nname: roleplay-conventions\n---\nLive as your character."), 0o644)
	_ = os.WriteFile(filepath.Join(skillsDir, "kazusa-deliveries", "SKILL.md"), []byte(
		"---\nname: kazusa-deliveries\n---\n\n"+
			"## plans-day\nPlans for {when}, {date}\n\n"+
			"## noted\nWhat you noted:\n\n"+
			"## noted-row\n- {time} {text}\n\n"+
			"## noted-row-same\n- {text}\n\n"+
			"## voice-anchor\nThink and act as {name}.\n\n{who}\n\n"+
			"## language-header\nYou speak {language}.\n\n"+
			"## language-footer\nReply in {language}.\n\n"+
			"## mind-more\nUse recall for more.\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(wikiDir, "characters", "alice.md"), []byte(
		"---\nname: Alice\n---\n# Alice\n\nFriends with [[bob|him]].\n\n## Voice\nKnown by: alice\n\nDry and fond of [[bob]].\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(wikiDir, "characters", "bob.md"), []byte(
		"---\nname: Bob Smith\n---\n# Bob Smith\n",
	), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "alice", "MEMORY.md"), []byte(
		"## Plans recorded for 2026-11-22\n- Meet [[bob]] at noon.\n",
	), 0o644)

	st, err := store.Open(filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob Smith", Location: "cafe"})
	_ = st.SetWorldJSON("general_settings", map[string]any{"language": "Japanese"})

	nowMS := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC).UnixMilli()
	_ = st.SetAgentJSON("alice", "task", taskman.ActiveTask{
		ID:          "t1",
		Type:        taskman.CatEating,
		Description: "Having parfaits",
		StartedAtMS: nowMS - 15*60_000,
		EndAtMS:     nowMS + 30*60_000,
	})
	_ = st.SetAgentJSON("alice", "turn-notes", taskman.ActivityNotes{
		TaskID: "t1",
		Notes:  []taskman.TurnNote{{RunID: "r1", AtMS: nowMS - 10*60_000, Text: "Sweet mint"}},
	})

	srv := &Server{
		store:         st,
		wikiDir:       wikiDir,
		workspacesDir: wsDir,
	}
	sysPrompt, msgs, _, _, _ := srv.assembleKazusaContext(
		context.Background(),
		"alice", "alice", "alice", "direct:bob", "Hey Alice!",
		nowMS, false, false,
		worldPackageMeta{UserID: "user:sensei", UserName: "Sensei"},
		core.ConsoleIDs{Agent: "arona", Member: "arona"},
	)

	// 1. System prompt renders wikilinks, includes language-header, excludes language-footer, and never duplicates card.
	if !strings.Contains(sysPrompt, "Friends with Bob Smith.") {
		t.Fatalf("expected wikilink rendered in system prompt, got: %s", sysPrompt)
	}
	if !strings.Contains(sysPrompt, "You speak Japanese.") {
		t.Fatalf("expected language-header in system prompt")
	}
	if strings.Contains(sysPrompt, "Reply in Japanese.") {
		t.Fatalf("language-footer must be in voice-anchor, not systemPrompt")
	}
	if strings.Count(sysPrompt, "# Alice") != 1 {
		t.Fatalf("expected character card exactly once in systemPrompt, got %d", strings.Count(sysPrompt, "# Alice"))
	}

	// 2. Verify message blocks: memory (withPlanHeadings + wikilinks), situation (exact headings + noted), voice-anchor (with language-footer), turn.
	var joined []string
	for _, m := range msgs {
		joined = append(joined, m.Role+"::"+m.Content)
	}
	all := strings.Join(joined, "\n===\n")
	if !strings.Contains(all, "## Plans for tomorrow, Sun 2026-11-22") || !strings.Contains(all, "Meet Bob Smith at noon.") {
		t.Fatalf("expected relative plan heading and rendered wikilink in memory block, got:\n%s", all)
	}
	if !strings.Contains(all, "Current simulation time") || !strings.Contains(all, "### Current activity") || !strings.Contains(all, `Activity: "eating"`) || !strings.Contains(all, "What you noted:") || !strings.Contains(all, "### How you feel") {
		t.Fatalf("expected exact kazusa-ref situation format, got:\n%s", all)
	}
	// Voice-anchor must appear right before the active turn and carry language-footer + rendered wikilink.
	if len(msgs) < 3 {
		t.Fatalf("expected at least 3 messages, got %d", len(msgs))
	}
	anchor := msgs[len(msgs)-2].Content
	if !strings.Contains(anchor, "Think and act as Alice.") || !strings.Contains(anchor, "Dry and fond of Bob Smith.") || !strings.Contains(anchor, "Reply in Japanese.") {
		t.Fatalf("expected voice-anchor with rendered wikilink and language-footer before turn, got:\n%s", anchor)
	}
	if msgs[len(msgs)-1].Content != "Hey Alice!" {
		t.Fatalf("expected final message to be turn userText, got %q", msgs[len(msgs)-1].Content)
	}
}
