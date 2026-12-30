package core

import (
	"os"
	"path/filepath"
)

// SharedDir resolves `<worldOrAppDir>/shared/<name>` with cwd fallback,
// mirroring `sharedDir` in kazusa-ref `src/shared-dir.ts`.
func SharedDir(baseDir, name string) string {
	fromCwd, err := filepath.Abs(filepath.Join("shared", name))
	if err == nil {
		if _, serr := os.Stat(fromCwd); serr == nil {
			return fromCwd
		}
	}
	if baseDir != "" {
		cand := filepath.Join(baseDir, "shared", name)
		if _, serr := os.Stat(cand); serr == nil {
			return cand
		}
		return cand
	}
	return filepath.Join("shared", name)
}
