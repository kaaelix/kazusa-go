package worldupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPlanApplyReportAndFinish(t *testing.T) {
	baseDir := t.TempDir()
	tmplDir := t.TempDir()
	liveDir := t.TempDir()

	write := func(root, rel, content string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(content), 0o644)
	}

	write(baseDir, "shared/wiki/characters/kazusa.md", "---\nname: Kazusa\n---\n\n# Kazusa\n\n## Notes\n\n- old note\n")
	write(tmplDir, "shared/wiki/characters/kazusa.md", "---\nname: Kazusa\n---\n\n# Kazusa\n\n## Notes\n\n- creator new\n")
	write(tmplDir, "shared/wiki/characters/airisa.md", "---\nname: Airisa\n---\n\n# Airisa\n")
	write(liveDir, "shared/wiki/characters/kazusa.md", "---\nname: Kazusa\n---\n\n# Kazusa\n\n## Notes\n\n- live note\n")

	if got := UpgradedPath("shared/wiki/entities/characters/kazusa.md"); got != "shared/wiki/characters/kazusa.md" {
		t.Fatalf("unexpected UpgradedPath: %s", got)
	}
	if area, ch := AreaOf("workspaces/kazusa/wiki/concepts/cafe.md"); area != "workspaces/*/wiki/concepts" || ch != "kazusa" {
		t.Fatalf("unexpected AreaOf: %s %s", area, ch)
	}

	base := FolderTree(baseDir)
	tmpl := FolderTree(tmplDir)
	plan := PlanUpdate(liveDir, tmpl, base, "keep")
	if len(plan.NewCharacters) != 1 || plan.NewCharacters[0] != "airisa" {
		t.Fatalf("expected new character airisa, got %+v", plan.NewCharacters)
	}
	rep, err := OpenReport(liveDir, plan, "keep", "v1", "v2", "2.0.0")
	if err != nil || rep.Version != "2.0.0" {
		t.Fatalf("OpenReport failed: %+v err=%v", rep, err)
	}
	if err := ApplyUpdate(liveDir, tmpl, plan, base); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(liveDir, "shared/wiki/characters/airisa.md")); err != nil {
		t.Fatalf("expected airisa added: %v", err)
	}
	fin, err := FinishUpdate(liveDir)
	if err != nil || fin.To != "v2" {
		t.Fatalf("FinishUpdate failed: %+v err=%v", fin, err)
	}
	if after, _ := ReadReport(liveDir); after != nil {
		t.Fatal("expected report removed after FinishUpdate")
	}
}
