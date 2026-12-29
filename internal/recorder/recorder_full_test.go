package recorder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecorderCallsAndMemorySnapshots(t *testing.T) {
	var seen OwnCall
	SetCallSink(func(c OwnCall) { seen = c })
	defer SetCallSink(nil)
	NoteCall(OwnCall{Kind: "decision", Model: "jev-1"})
	if seen.Kind != "decision" || seen.Model != "jev-1" {
		t.Fatalf("unexpected call sink: %+v", seen)
	}

	if !CharacterMemory("kazusa/MEMORY.md") || !CharacterMemory("kazusa/wiki/bob.md") || CharacterMemory(".hidden/MEMORY.md") {
		t.Fatal("unexpected CharacterMemory classification")
	}
	if !Markdown("docs/a.md") || Markdown(".git/a.md") {
		t.Fatal("unexpected Markdown classification")
	}

	recDir := t.TempDir()
	ws := t.TempDir()
	memFile := filepath.Join(ws, "kazusa", "MEMORY.md")
	_ = os.MkdirAll(filepath.Dir(memFile), 0o755)
	_ = os.WriteFile(memFile, []byte("v1"), 0o644)

	r := New(recDir, true)
	r.WatchMemory([]MemoryRoot{{Dir: ws, Label: "workspaces", Keep: CharacterMemory}}, 100)
	r.Written(memFile, "v1", 110) // duplicate ignored
	r.Written(memFile, "v2", 120)
	r.Deleted(memFile, 130)

	raw, err := os.ReadFile(filepath.Join(recDir, "memory.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 memory events (v1, v2, deleted), got %d:\n%s", len(lines), string(raw))
	}
}
