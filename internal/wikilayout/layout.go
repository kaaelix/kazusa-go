package wikilayout

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// START is the folder inside a character's workspace holding `MEMORY.md` and `wiki/`
// as they were before their first night (`memory/sleep.ts`). Publishing sends these,
// and nothing else reads them.
const START = ".start"

var (
	userPrefixRe = regexp.MustCompile(`^user:`)
	fmSplitRe    = regexp.MustCompile(`\r?\n---(?:\r?\n|$)`)
	placeIDRe    = regexp.MustCompile(`(?m)^place_id:`)
	fmHeaderRe   = regexp.MustCompile(`^---\r?\n`)
)

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// CharactersDir returns the folder of character pages, in either layout.
// Mirrors `charactersDir` in kazusa-ref `wiki-layout.ts`.
func CharactersDir(wikiRoot string) string {
	older := filepath.Join(wikiRoot, "entities", "characters")
	if !dirExists(filepath.Join(wikiRoot, "characters")) && dirExists(older) {
		return older
	}
	return filepath.Join(wikiRoot, "characters")
}

// CharacterFile returns a character's page path, in either layout.
// Mirrors `characterFile` in kazusa-ref `wiki-layout.ts`.
func CharacterFile(wikiRoot, id string) string {
	return filepath.Join(CharactersDir(wikiRoot), userPrefixRe.ReplaceAllString(id, "")+".md")
}

// PlaceDirs returns the folders that can hold place pages, in either layout.
// Mirrors `placeDirs` in kazusa-ref `wiki-layout.ts`.
func PlaceDirs(wikiRoot string) []string {
	candidates := []string{
		filepath.Join(wikiRoot, "concepts"),
		filepath.Join(wikiRoot, "entities", "places"),
	}
	var out []string
	for _, dir := range candidates {
		if dirExists(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// HasPlace reports whether a page's frontmatter has the `place_id:` component.
// Mirrors `hasPlace` in kazusa-ref `wiki-layout.ts`.
func HasPlace(text string) bool {
	parts := fmSplitRe.Split(text, 2)
	head := parts[0]
	if !fmHeaderRe.MatchString(head) {
		return false
	}
	return placeIDRe.MatchString(head)
}

// NewPlaceDir returns where a new place page goes: beside the others.
// Mirrors `newPlaceDir` in kazusa-ref `wiki-layout.ts`.
func NewPlaceDir(wikiRoot string) string {
	if dirExists(filepath.Join(wikiRoot, "characters")) || !dirExists(filepath.Join(wikiRoot, "entities")) {
		return filepath.Join(wikiRoot, "concepts")
	}
	return filepath.Join(wikiRoot, "entities", "places")
}

// WithStart returns a character's workspace folder and its `.start` copy.
// Mirrors `withStart` in kazusa-ref `wiki-layout.ts`.
func WithStart(workspace string) []string {
	return []string{workspace, filepath.Join(workspace, START)}
}

// ToPosixRel converts a relative path to forward slashes.
func ToPosixRel(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		rel = filepath.Base(p)
	}
	return filepath.ToSlash(strings.TrimPrefix(rel, "./"))
}
