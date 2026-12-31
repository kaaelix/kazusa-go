package world

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
)

// NightsKept mirrors `NIGHTS_KEPT` in kazusa-ref `world/starts.ts`.
const NightsKept = 7

// WriteStart copies `MEMORY.md` and `wiki/` (excluding `wiki/days`) into `.start/`,
// replacing any paths in `before` (nil value deletes the file in `.start/`).
// Mirrors `writeStart` in kazusa-ref `world/starts.ts`.
func WriteStart(workspace string, before map[string]*string) error {
	startDir := filepath.Join(workspace, wikilayout.START)
	tmpDir := startDir + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	memSrc := filepath.Join(workspace, "MEMORY.md")
	memBytes := []byte{}
	if raw, err := os.ReadFile(memSrc); err == nil {
		memBytes = raw
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "MEMORY.md"), memBytes, 0o644); err != nil {
		return err
	}
	wikiSrc := filepath.Join(workspace, "wiki")
	diaryDir := filepath.Join(wikiSrc, "days")
	storiesDir := filepath.Join(wikiSrc, "stories")
	if info, err := os.Stat(wikiSrc); err == nil && info.IsDir() {
		if err := filepath.WalkDir(wikiSrc, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p == diaryDir || p == storiesDir {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(wikiSrc, p)
			if err != nil {
				return err
			}
			dst := filepath.Join(tmpDir, "wiki", rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(dst, data, 0o644)
		}); err != nil {
			return err
		}
	}
	for rel, content := range before {
		to := filepath.Join(tmpDir, filepath.FromSlash(rel))
		_ = os.Remove(to)
		if content == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, []byte(*content), 0o644); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(startDir)
	return os.Rename(tmpDir, startDir)
}

// DropStart removes `.start/` and leaves `wiki/days/.gitkeep` to record that the character slept.
// Mirrors `dropStart` in kazusa-ref `world/starts.ts`.
func DropStart(workspace string) error {
	startDir := filepath.Join(workspace, wikilayout.START)
	if _, err := os.Stat(startDir); err != nil {
		return nil
	}
	diaryDir := filepath.Join(workspace, "wiki", "days")
	if err := os.MkdirAll(diaryDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(diaryDir, ".gitkeep"), nil, 0o644); err != nil {
		return err
	}
	return os.RemoveAll(startDir)
}
