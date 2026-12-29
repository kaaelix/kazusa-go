package world

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// LoadWikiDir imports places and characters from a Kazusa World Wiki directory into SQLite + WorldMap.
func LoadWikiDir(wikiDir string, st *store.Store, wm *location.WorldMap) (placesLoaded, charsLoaded int, err error) {
	info, statErr := os.Stat(wikiDir)
	if statErr != nil || !info.IsDir() {
		return 0, 0, statErr
	}

	err = filepath.WalkDir(wikiDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return walkErr
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		rel, _ := filepath.Rel(wikiDir, path)
		page := markdown.ParsePage(string(raw), rel)

		if page.Frontmatter.PlaceID != "" {
			entryMin := 1.0
			if page.Frontmatter.EntryMinutes != nil {
				entryMin = *page.Frontmatter.EntryMinutes
			}
			node := location.PlaceNode{
				ID:           page.Frontmatter.PlaceID,
				Name:         page.Name,
				Aliases:      page.Frontmatter.Aliases,
				Parent:       page.Frontmatter.Parent,
				Summary:      page.Summary,
				EntryMinutes: entryMin,
				Connections:  page.Frontmatter.Connections,
			}
			wm.AddPlace(node)
			desc := page.Summary
			if desc == "" {
				desc = page.Lead
			}
			_ = st.UpsertPlace(store.Place{
				ID:          node.ID,
				Name:        node.Name,
				Description: desc,
			})
			placesLoaded++
			return nil
		}

		if page.Kind == "person" {
			loc := page.Frontmatter.Home
			_ = st.UpsertCharacter(store.Character{
				ID:       page.ID,
				Name:     page.Name,
				Location: loc,
				Activity: "idle",
				Mood:     "calm",
				Prompt:   page.Lead,
			})
			charsLoaded++
		}
		return nil
	})
	return placesLoaded, charsLoaded, err
}

// SeedDefaultIfEmpty ensures the world has at least the starter Console Room and ARONA.
func SeedDefaultIfEmpty(wikiDir string, st *store.Store, wm *location.WorldMap) {
	places, _ := st.ListPlaces()
	chars, _ := st.ListCharacters()
	if len(places) > 0 || len(chars) > 0 {
		for _, p := range places {
			wm.AddPlace(location.PlaceNode{ID: p.ID, Name: p.Name, Summary: p.Description, EntryMinutes: 1})
		}
		// Hydrate real route graph (aliases, parent, entryMinutes, connections) from wikiDir
		// without overwriting persisted character states in SQLite.
		if wikiDir != "" {
			if info, err := os.Stat(wikiDir); err == nil && info.IsDir() {
				_ = filepath.WalkDir(wikiDir, func(path string, d fs.DirEntry, walkErr error) error {
					if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
						return walkErr
					}
					raw, readErr := os.ReadFile(path)
					if readErr != nil {
						return nil
					}
					rel, _ := filepath.Rel(wikiDir, path)
					page := markdown.ParsePage(string(raw), rel)
					if page.Frontmatter.PlaceID == "" {
						return nil
					}
					entryMin := 1.0
					if page.Frontmatter.EntryMinutes != nil {
						entryMin = *page.Frontmatter.EntryMinutes
					}
					wm.AddPlace(location.PlaceNode{
						ID:           page.Frontmatter.PlaceID,
						Name:         page.Name,
						Aliases:      page.Frontmatter.Aliases,
						Parent:       page.Frontmatter.Parent,
						Summary:      page.Summary,
						EntryMinutes: entryMin,
						Connections:  page.Frontmatter.Connections,
					})
					return nil
				})
			}
		}
		return
	}
	if wikiDir != "" {
		pl, ch, err := LoadWikiDir(wikiDir, st, wm)
		if err == nil && (pl > 0 || ch > 0) {
			return
		}
	}
	wm.AddPlace(location.PlaceNode{
		ID:           "console_room",
		Name:         "Console Room",
		Summary:      "ARONA's small quiet office, just outside the world.",
		EntryMinutes: 0,
	})
	_ = st.UpsertPlace(store.Place{
		ID:          "console_room",
		Name:        "Console Room",
		Description: "A desk, a chair and a window onto a world that has yet to be written.",
	})
	_ = st.UpsertCharacter(store.Character{
		ID:       "arona",
		Name:     "ARONA",
		Location: "console_room",
		Activity: "observing",
		Mood:     "cheerful",
		Prompt:   "ARONA runs this world from a small quiet office just outside it. Cheerful, curious, dependable, precise.",
	})
}
