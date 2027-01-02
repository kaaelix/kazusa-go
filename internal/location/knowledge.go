package location

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

type PlaceCard struct {
	PlaceID string   `json:"placeId"`
	Aliases []string `json:"aliases"`
}

// PlacesNamedIn mirrors `placesNamedIn` in kazusa-ref `location/knowledge.ts`.
func PlacesNamedIn(wm *WorldMap, text string) []string {
	haystack := strings.ToLower(text)
	if haystack == "" || wm == nil {
		return []string{}
	}
	ids := make([]string, 0, len(wm.Places))
	for id := range wm.Places {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	matched := make([]string, 0)
	for _, id := range ids {
		p := wm.Places[id]
		names := append([]string{p.Name}, p.Aliases...)
		for _, n := range names {
			if len([]rune(n)) >= 3 && strings.Contains(haystack, strings.ToLower(n)) {
				matched = append(matched, id)
				break
			}
		}
	}
	return matched
}

// ReadPlaceCards reads personal wiki place cards from `<workspaceDir>/wiki`.
// Unreadable cards are skipped and reported via optional `warn` callback.
func ReadPlaceCards(workspaceDir string, warn ...func(string)) []PlaceCard {
	var warnFn func(string)
	if len(warn) > 0 {
		warnFn = warn[0]
	}
	var files []string
	for _, dir := range wikilayout.PlaceDirs(filepath.Join(workspaceDir, "wiki")) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && warnFn != nil {
				warnFn(fmt.Sprintf("Location: unreadable place card dir %s: %v", dir, err))
			}
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				files = append(files, filepath.Join(dir, e.Name()))
			}
		}
	}
	sort.Strings(files)
	cards := make([]PlaceCard, 0, len(files))
	for _, filePath := range files {
		file := filepath.Base(filePath)
		raw, err := os.ReadFile(filePath)
		if err != nil {
			if warnFn != nil {
				warnFn(fmt.Sprintf("Location: unreadable place card %s: %v", file, err))
			}
			continue
		}
		s := strings.ReplaceAll(string(raw), "\r\n", "\n")
		var fm struct {
			PlaceID string   `yaml:"place_id"`
			Aliases []string `yaml:"aliases"`
		}
		if m := reOpeningFM.FindStringSubmatch(s); len(m) >= 2 {
			if err := yaml.Unmarshal([]byte(m[1]), &fm); err != nil {
				if warnFn != nil {
					warnFn(fmt.Sprintf("Location: unreadable place card %s: %v", file, err))
				}
				continue
			}
		}
		id := fm.PlaceID
		if id == "" {
			id = strings.TrimSuffix(file, ".md")
		}
		aliases := fm.Aliases
		if aliases == nil {
			aliases = []string{}
		}
		cards = append(cards, PlaceCard{PlaceID: id, Aliases: aliases})
	}
	return cards
}

// WritePlaceStub creates a personal place card if missing, never overwriting existing ones.
func WritePlaceStub(workspaceDir string, place PlaceNode, atMS int64) (bool, error) {
	dir := wikilayout.NewPlaceDir(filepath.Join(workspaceDir, "wiki"))
	target := filepath.Join(dir, place.ID+".md")
	if _, err := os.Stat(target); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	fm := map[string]any{
		"pageType":          "entity",
		"entityType":        "place",
		"place_id":          place.ID,
		"name":              place.Name,
		"learned":           "been there",
		"first_visited_iso": time.UnixMilli(atMS).UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	b, err := yaml.Marshal(fm)
	if err != nil {
		return false, err
	}
	tmp := filepath.Join(dir, "."+place.ID+"."+uuid.NewString()+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	if _, err := f.Write([]byte("---\n" + string(b) + "---\n")); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}
