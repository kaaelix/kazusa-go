package memory_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestMemoryIndexAndRetrieveFull(t *testing.T) {
	tmp := t.TempDir()
	worldDir := filepath.Join(tmp, "wiki")
	charsDir := filepath.Join(worldDir, "characters")
	conceptsDir := filepath.Join(worldDir, "concepts")
	wsDir := filepath.Join(tmp, "ws", "kazusa", "wiki", "characters")
	_ = os.MkdirAll(charsDir, 0o755)
	_ = os.MkdirAll(conceptsDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	_ = os.WriteFile(filepath.Join(charsDir, "yoshimi.md"), []byte(`---
name: Ibaragi Yoshimi
short_name: Yoshimi
summary: Short-tempered sweets lover.
everyone: knows
---
# Ibaragi Yoshimi
Loves strawberry shortcake and argues constantly.
`), 0o644)
	_ = os.WriteFile(filepath.Join(conceptsDir, "festival.md"), []byte(`---
name: Autumn Festival
summary: Annual school festival with cake stalls.
everyone: knows
---
# Autumn Festival
The baking club prepares strawberry tart displays for visitors.
`), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "yoshimi.md"), []byte(`---
name: Yoshimi
relation: clubmate
---
# Yoshimi
## Notes
- 2026-12-01 (seen it, sure): Brought extra pudding today.
`), 0o644)

	mi, err := memory.NewMemoryIndex(memory.MemoryIndexOptions{
		WorldDir:     worldDir,
		Model:        "test-model",
		WorkspaceDir: func(id string) string { return filepath.Join(tmp, "ws", id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mi.Close()

	// Prime world & personal wiki scopes (matches MemoryIndex lazy sync).
	mi.World()
	mi.Personal("kazusa")

	// Vector storage + Nearest (exact chunk text matches L1 lead).
	if err := mi.AddVectors([][2]any{{"Loves strawberry shortcake and argues constantly.", []float32{1, 0, 0}}}, "test-model"); err != nil {
		t.Fatal(err)
	}
	if prog := mi.EmbeddingProgress(); prog.Embedded < 1 || prog.Total < 2 {
		t.Fatalf("unexpected embedding progress: %+v", prog)
	}

	req := memory.BrainRequest(
		"kazusa",
		"[Tue 16:00]\n- [Yoshimi `yoshimi` Tue 16:00] (chat:direct:yoshimi): Are we baking strawberry tart for the festival?",
		"",
		[]string{"yoshimi"},
		nil,
		1796140800000,
	)
	entities := memory.RetrieveFull(mi, req)
	if len(entities) == 0 || entities[0].ID != "yoshimi" {
		t.Fatalf("expected yoshimi first, got %+v", entities)
	}
	if got := memory.Spoken(memory.RetrievalCase{
		From: [2]string{"Yoshimi", "yoshimi"},
		Text: "pudding time",
	}); got != "pudding time" {
		t.Fatalf("unexpected spoken(): %q", got)
	}
	// MentionsIn test
	cands := []markdown.Page{{ID: "yoshimi", Kind: "person", Name: "Ibaragi Yoshimi", ShortName: "Yoshimi"}}
	m := memory.MentionsIn("Did Yoshimi eat the cake?", cands, "recall")
	if len(m) != 1 || m[0] != "yoshimi" {
		t.Fatalf("unexpected mentions: %v", m)
	}
	txt, _ := memory.RenderOnYourMind(entities, memory.RenderOptions{
		MaxTokens: 2000,
		NameOf:    func(id string) string { return id },
	})
	if !strings.Contains(txt, "clubmate") {
		t.Fatalf("expected clubmate in rendered output:\n%s", txt)
	}
}
