package world

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var unsavedDirs = map[string]bool{
	"cache":                true,
	"logs":                 true,
	"media":                true,
	"tmp":                  true,
	"worktree-projections": true,
}

var cacheFiles = map[string]bool{
	".state/kazusa/memory-vectors.sqlite": true,
}

func IsUpdating(worldDir string) bool {
	_, err := os.Stat(filepath.Join(worldDir, ".state", "kazusa", "world-update", "report.json"))
	return err == nil
}

// StateDatabases lists `.sqlite` databases under `.state/` excluding runtime caches.
func StateDatabases(worldDir string) []string {
	stateDir := filepath.Join(worldDir, ".state")
	var found []string
	_ = filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(worldDir, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if filepath.Dir(rel) == ".state" && unsavedDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".sqlite") && !cacheFiles[rel] {
			found = append(found, rel)
		}
		return nil
	})
	sort.Strings(found)
	return found
}

// SentPictureFiles lists user-sent pictures stored separately from databases.
func SentPictureFiles(worldDir string) []string {
	dir := filepath.Join(worldDir, ".state", "kazusa", "sent-pictures")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, ".state/kazusa/sent-pictures/"+e.Name())
		}
	}
	sort.Strings(out)
	return out
}
