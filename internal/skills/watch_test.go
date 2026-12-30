package skills

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchSkillsDetectsEditsAndCoalescesBursts(t *testing.T) {
	defer StopWatchingSkills()
	tmp := t.TempDir()
	sharedSkills := filepath.Join(tmp, "shared", "skills")
	charSkill := filepath.Join(tmp, "workspaces", "kazusa", "skills", "tea")
	if err := os.MkdirAll(sharedSkills, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(charSkill, 0o755); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	WatchSkills([]SkillRoot{
		SkillsFolder(sharedSkills),
		{Dir: filepath.Join(tmp, "workspaces"), Skills: CharacterSkillsRe},
	}, func() {
		calls.Add(1)
	}, nil, 100*time.Millisecond)

	// Burst of two writes should trigger onChange.
	if err := os.WriteFile(filepath.Join(charSkill, "SKILL.md"), []byte("---\nname: tea\n---\nv1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(charSkill, "SKILL.md"), []byte("---\nname: tea\n---\nv2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced watch callback, got %d", got)
	}
	StopWatchingSkills()
}
