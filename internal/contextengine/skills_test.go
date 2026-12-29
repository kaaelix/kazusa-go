package contextengine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkillLoaderPriority(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	worldDir := filepath.Join(base, "world")
	_ = os.MkdirAll(filepath.Join(ws, "skills", "demo"), 0o755)
	_ = os.MkdirAll(filepath.Join(worldDir, "demo"), 0o755)
	_ = os.WriteFile(filepath.Join(worldDir, "demo", "SKILL.md"), []byte("---\nname: demo\n---\nworld body"), 0o644)
	_ = os.WriteFile(filepath.Join(ws, "skills", "demo", "SKILL.md"), []byte("---\nname: demo\n---\nchar body"), 0o644)

	loader := NewSkillLoader(worldDir, "", func(id string) string {
		if id == "arona" {
			return ws
		}
		return ""
	})
	doc, err := loader.Load("demo", "arona")
	if err != nil || doc.Body != "char body" {
		t.Fatalf("expected char body override, got %+v err=%v", doc, err)
	}
	doc2, err := loader.Load("demo", "other")
	if err != nil || doc2.Body != "world body" {
		t.Fatalf("expected world body fallback, got %+v err=%v", doc2, err)
	}
}
