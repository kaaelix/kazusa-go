package world

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reOwnPage       = regexp.MustCompile(`^(?:MEMORY|wiki/(?:characters|concepts|entities)/.+)\.md$`)
	reOpeningFront  = regexp.MustCompile(`^---\r?\n[\s\S]*?\r?\n---(?:\r?\n|$)`)
)

// KeptNight mirrors `KeptNight` used by `beforeNights` in `world/starts.ts`.
type KeptNight struct {
	Preimages  map[string]*string
	Postimages map[string]*string
}

func startLinesOf(content string) []string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	front := ""
	if loc := reOpeningFront.FindStringIndex(content); loc != nil {
		front = content[:loc[1]]
	}
	var out []string
	for _, line := range strings.Split(front, "\n") {
		t := strings.TrimSpace(line)
		if len(t) >= 20 && !strings.HasPrefix(t, "#") {
			out = append(out, t)
		}
	}
	for _, line := range strings.Split(content[len(front):], "\n") {
		t := strings.TrimSpace(line)
		if t != "" && !strings.HasPrefix(t, "#") {
			out = append(out, t)
		}
	}
	return out
}

// BeforeNights mirrors `beforeNights` in kazusa-ref `world/starts.ts`.
// Returns nil when the pre-first-night state cannot be determined with certainty.
func BeforeNights(worldDir, id string, nights []KeptNight, turnsOfNights int) map[string]*string {
	if len(nights) == 0 || len(nights) >= NightsKept {
		return nil
	}
	home := filepath.Join(worldDir, "workspaces", id)
	var pages []string
	pageSet := map[string]bool{}
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rErr := filepath.Rel(home, p)
		if rErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if reOwnPage.MatchString(rel) {
			pages = append(pages, rel)
			pageSet[rel] = true
		}
		return nil
	})
	before := map[string]*string{}
	written := map[string]bool{}
	for _, n := range nights {
		for kept, content := range n.Preimages {
			file := strings.ReplaceAll(kept, `\`, "/")
			if strings.HasPrefix(file, "wiki/days/") {
				continue
			}
			if !reOwnPage.MatchString(file) {
				return nil
			}
			if pageSet[file] {
				before[file] = content
			}
			had := map[string]bool{}
			if content != nil {
				for _, l := range startLinesOf(*content) {
					had[l] = true
				}
			}
			if post, ok := n.Postimages[kept]; ok && post != nil {
				for _, l := range startLinesOf(*post) {
					if !had[l] {
						written[l] = true
					}
				}
			}
		}
	}
	for _, file := range pages {
		if _, ok := before[file]; ok {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(file)))
		if err != nil {
			continue
		}
		for _, l := range startLinesOf(string(raw)) {
			if written[l] {
				return nil
			}
		}
	}
	if turnsOfNights != len(nights) {
		return nil
	}
	return before
}

// RecoverStarts mirrors `recoverStarts` in kazusa-ref `world/starts.ts`.
func RecoverStarts(worldDir string, nightsByAgent func(id string) []KeptNight, turnsByAgent func(id string) int) []string {
	workspaces := filepath.Join(worldDir, "workspaces")
	entries, err := os.ReadDir(workspaces)
	if err != nil {
		return nil
	}
	var recovered []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		home := filepath.Join(workspaces, id)
		if _, err := os.Stat(filepath.Join(home, ".start")); err == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(home, "wiki", "stories")); err == nil {
			continue
		}
		before := BeforeNights(worldDir, id, nightsByAgent(id), turnsByAgent(id))
		if before == nil {
			continue
		}
		if err := WriteStart(home, before); err == nil {
			recovered = append(recovered, id)
		}
	}
	return recovered
}
