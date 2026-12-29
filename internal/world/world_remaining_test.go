package world_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func TestPackageLanguageAndGeneral(t *testing.T) {
	dir := t.TempDir()
	pkg := `{
  "name": "trinity",
  "displayName": "Trinity World",
  "version": "1.0.0",
  "author": {"name": "Sensei"},
  "kazusa": {
    "language": "ja",
    "systemAgent": "arona",
    "defaultCharacters": ["kazusa", "ghost"]
  }
}`
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644)
	if lang := world.SpokenByCharacters(dir); lang != "Japanese" {
		t.Fatalf("got lang %q, want Japanese", lang)
	}
	cred, ok := world.CreditOf(dir)
	if !ok || cred.Name != "Trinity World" || cred.Author != "Sensei" {
		t.Fatalf("unexpected credit: %+v", cred)
	}
	wp, _ := world.ReadWorldPackage(dir)
	gen := world.GeneralOf(wp, []string{"kazusa", "arona"}, dir)
	if len(gen.DefaultCharacters) != 1 || gen.DefaultCharacters[0] != "kazusa" {
		t.Fatalf("unexpected default chars: %+v", gen.DefaultCharacters)
	}

	// Cannot assign currently played character as systemAgent
	sys := "kazusa"
	_, err := world.ApplyGeneral(map[string]any{}, world.GeneralChange{HasSystemAgent: true, SystemAgent: &sys}, []string{"kazusa"}, "kazusa", nil)
	if err == nil {
		t.Fatal("expected error assigning played character as systemAgent")
	}
}

func TestReleaseValidationAndOverLimit(t *testing.T) {
	if _, ok := world.ValidateSettingsJSON("package.json", `{"name":"w","displayName":"W","version":"1.0.0","private":true,"repository":{"type":"git","url":"https://x"},"kazusa":{"plugins":{"entries":{"kazusa":{}}}}}`); ok {
		t.Fatal("kazusa plugin entry override must be rejected")
	}
	maxBytes := int64(100)
	over := world.FindOverLimit([]world.CommittedFile{{Path: "shared/wiki/a.md", Bytes: 200}}, world.ReleaseLimits{Page: world.LimitSpec{Bytes: &maxBytes}})
	if over == nil || over.Of != "page" || over.Unit != "bytes" {
		t.Fatalf("expected page bytes over-limit, got %+v", over)
	}
}

func TestBeforeNightsRecovery(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "workspaces", "kazusa")
	_ = os.MkdirAll(ws, 0o755)
	_ = os.WriteFile(filepath.Join(ws, "MEMORY.md"), []byte("# Kazusa\nNew line after sleep\n"), 0o644)

	pre := "# Kazusa\nOriginal line\n"
	post := "# Kazusa\nNew line after sleep\n"
	nights := []world.KeptNight{{
		Preimages:  map[string]*string{"MEMORY.md": &pre},
		Postimages: map[string]*string{"MEMORY.md": &post},
	}}
	got := world.RecoverStarts(dir, func(string) []world.KeptNight { return nights }, func(string) int { return 1 })
	if len(got) != 1 || got[0] != "kazusa" {
		t.Fatalf("expected kazusa recovered, got %v", got)
	}
	raw, err := os.ReadFile(filepath.Join(ws, ".start", "MEMORY.md"))
	if err != nil || string(raw) != pre {
		t.Fatalf("unexpected recovered start: %q err=%v", string(raw), err)
	}
}
