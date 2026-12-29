package skills

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCharacterSkillsAndRevision(t *testing.T) {
	ws := t.TempDir()
	pub := filepath.Join(ws, "skills", "baking")
	hid := filepath.Join(ws, "skills", "secret")
	_ = os.MkdirAll(pub, 0o755)
	_ = os.MkdirAll(hid, 0o755)
	_ = os.WriteFile(filepath.Join(pub, "SKILL.md"), []byte("---\nname: baking\ndescription: Bake tarts\n---\nBody\n"), 0o644)
	_ = os.WriteFile(filepath.Join(hid, "SKILL.md"), []byte("---\nname: secret\ndisable-model-invocation: true\n---\nBody\n"), 0o644)

	found := CharacterSkills(nil, []string{"kazusa"}, EngineSkills(), func(string) string { return ws })
	if len(found["baking"]) != 1 || len(found["secret"]) != 0 {
		t.Fatalf("unexpected skills: %+v", found)
	}
	rev := SkillRevision("baking", found["baking"], ws)
	if len(rev) != 12 {
		t.Fatalf("expected 12-hex revision, got %q", rev)
	}
}
