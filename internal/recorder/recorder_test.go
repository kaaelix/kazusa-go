package recorder

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecorderWritesGzipPrompt(t *testing.T) {
	dir := t.TempDir()
	rec := New(dir, true)
	rec.RecordPrompt(100, "arona", "r1", "turn", "sys prompt", "hello world")
	rec.RecordCall(map[string]any{"kind": "call", "agentId": "arona"})

	entries, err := os.ReadDir(filepath.Join(dir, "prompts", "system"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 deduped system prompt gz, got %+v err=%v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "calls.jsonl")); err != nil {
		t.Fatalf("expected calls.jsonl created: %v", err)
	}
}
