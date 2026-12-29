package world_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func TestPublishHelpersAndAuthoredPage(t *testing.T) {
	if id := world.BlobID([]byte("hello")); len(id) != 40 {
		t.Fatalf("unexpected blob id: %q", id)
	}
	if err := world.RefuseSecrets("a.json", `{"k":"sk-123456789012345678901234"}`); err == nil {
		t.Fatal("expected secret refusal")
	}

	raw := "---\nname: Kazusa\nseen: \"2026-12-01\"\n---\n\n# Kazusa\n\n## Plans recorded for 2026-12-02\n- sleep\n\n## Notes\n- 2026-12-01 (always known, sure): Plays bass.\n- 2026-12-02 (told by yoshimi, sure): Ate cake.\n"
	auth, ok := world.AuthoredPage(raw)
	if !ok || strings.Contains(auth, "seen:") || strings.Contains(auth, "Plans recorded") || strings.Contains(auth, "Ate cake") || !strings.Contains(auth, "Plays bass") {
		t.Fatalf("unexpected authoredPage:\n%s ok=%v", auth, ok)
	}
}

func TestSavesAndPublishGitFlow(t *testing.T) {
	git, ok := world.FindGit("")
	if !ok {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "shared", "wiki", "characters"), 0o755)
	pkg := `{"name":"test-world","displayName":"Test World","version":"0.1.0","private":true,"repository":{"type":"git","url":"https://github.com/x/y"},"kazusa":{"config":{"user":{"id":"user:sensei","name":"Sensei"}}}}`
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "shared", "wiki", "characters", "kazusa.md"), []byte("---\nname: Kazusa\n---\n\n# Kazusa\n"), 0o644)

	run := func(args ...string) {
		t.Helper()
		if _, err := git.RunRepoGit(dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	run("init", "-b", world.PlayBranch)
	run("config", "user.name", "Kazusa")
	run("config", "user.email", "kazusa@localhost")
	run("add", "package.json", "shared")
	run("commit", "-m", "init")

	// AutosaveStart + SaveGame + ListSaves + LoadGame
	created, err := world.AutosaveStart(git, dir, "0.5.0")
	if err != nil || !created {
		t.Fatalf("autosaveStart failed: created=%v err=%v", created, err)
	}
	_ = os.WriteFile(filepath.Join(dir, "shared", "wiki", "characters", "kazusa.md"), []byte("---\nname: Kazusa Changed\n---\n"), 0o644)
	if _, err := world.SaveGame(git, dir, "refs/saves/manual1", world.SaveGameOptions{Kind: "save", Name: "Slot 1"}); err != nil {
		t.Fatalf("saveGame failed: %v", err)
	}
	saves := world.ListSaves(git, dir)
	if len(saves) < 2 {
		t.Fatalf("expected >=2 saves, got %+v", saves)
	}
	if _, err := world.LoadGame(git, dir, world.RefAutosave); err != nil {
		t.Fatalf("loadGame failed: %v", err)
	}
	restored, _ := os.ReadFile(filepath.Join(dir, "shared", "wiki", "characters", "kazusa.md"))
	if strings.Contains(string(restored), "Changed") {
		t.Fatalf("expected loadGame to revert file, got %q", string(restored))
	}

	// Publish pipeline: ReadReleaseFiles -> StoreRelease -> ReleaseManifest -> CommitRelease
	files, _, err := world.ReadReleaseFiles(dir, world.ReleaseLimits{})
	if err != nil || len(files) == 0 {
		t.Fatalf("ReadReleaseFiles failed: len=%d err=%v", len(files), err)
	}
	stored, err := world.StoreRelease(git, dir, files)
	if err != nil {
		t.Fatalf("StoreRelease failed: %v", err)
	}
	manifest, err := world.ReleaseManifest(dir, "test-world", "0.2.0", "https://github.com/x/y", "", stored)
	if err != nil {
		t.Fatalf("ReleaseManifest failed: %v", err)
	}
	relCommit, err := world.CommitRelease(git, dir, stored, manifest, "0.2.0", "")
	if err != nil || len(relCommit) != 40 {
		t.Fatalf("CommitRelease failed: %q err=%v", relCommit, err)
	}
}
