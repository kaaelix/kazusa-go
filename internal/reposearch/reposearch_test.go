package reposearch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGuardAndGrepRepo(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "notes.md"), []byte("Hello Kazusa world\nSecond line\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("SECRET=123\n"), 0o644)

	if r := Refusal("read", map[string]any{"path": ".env"}, root, root); r == nil || r.Result != "secret-file" {
		t.Fatalf("expected secret-file refusal, got %+v", r)
	}
	if r := Refusal("read", map[string]any{"path": "../outside.txt"}, root, root); r == nil || r.Result != "outside-repository" {
		t.Fatalf("expected outside-repository refusal, got %+v", r)
	}
	if r := Refusal("read", map[string]any{"path": "notes.md"}, root, root); r != nil {
		t.Fatalf("expected allowed, got %+v", r)
	}

	res, err := GrepRepo(root, root, GrepOptions{Pattern: "kazusa", Glob: "*.md"})
	if err != nil || res.Total != 1 || res.Matches[0].File != "notes.md" || res.Matches[0].Line != 1 {
		t.Fatalf("unexpected grep result: %+v err=%v", res, err)
	}
	if r2, _ := GrepRepo(root, root, GrepOptions{Pattern: "SECRET"}); r2.Total != 0 {
		t.Fatalf("expected .env skipped from grep, got %+v", r2)
	}
}
