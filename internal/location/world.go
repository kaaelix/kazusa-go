package location

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type LoadedWorld struct {
	Map     *WorldMap
	Homes   map[string]string
	Version string
}

// LoadWorldDir loads all places and character homes from a Kazusa World Wiki dir with a SHA-256 content version.
func LoadWorldDir(wikiDir string) (*LoadedWorld, error) {
	info, err := os.Stat(wikiDir)
	if err != nil || !info.IsDir() {
		return nil, err
	}
	wm := NewWorldMap()
	homes := make(map[string]string)
	h := sha256.New()

	var files []string
	_ = filepath.WalkDir(wikiDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)

	for _, full := range files {
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(wikiDir, full)
		rel = filepath.ToSlash(rel)
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})

		page := markdown.ParsePage(string(raw), rel)
		if page.Frontmatter.PlaceID != "" {
			entry := 1.0
			if page.Frontmatter.EntryMinutes != nil {
				entry = *page.Frontmatter.EntryMinutes
			}
			wm.AddPlace(PlaceNode{
				ID:           page.Frontmatter.PlaceID,
				Name:         page.Name,
				Aliases:      page.Frontmatter.Aliases,
				Parent:       page.Frontmatter.Parent,
				Summary:      page.Summary,
				EntryMinutes: entry,
				Connections:  page.Frontmatter.Connections,
			})
		} else if page.Kind == "person" && page.Frontmatter.Home != "" {
			homes[page.ID] = page.Frontmatter.Home
		}
	}
	return &LoadedWorld{
		Map:     wm,
		Homes:   homes,
		Version: hex.EncodeToString(h.Sum(nil)),
	}, nil
}

// DescribeTravel formats a Trip into human/LLM-readable travel text.
func (m *WorldMap) DescribeTravel(trip Trip) string {
	if len(trip.Legs) <= 1 {
		return fmt.Sprintf("You are already at %s.", m.PlaceLabel(trip.To))
	}
	parts := make([]string, len(trip.Legs))
	for i, l := range trip.Legs {
		parts[i] = m.PlaceLabel(l.PlaceID)
	}
	return fmt.Sprintf("Traveling %s (about %.0f min).", strings.Join(parts, " → "), trip.UsualMinutes)
}

// RoutesFrom lists reachable direct destinations and usual minutes from `placeID`.
func (m *WorldMap) RoutesFrom(placeID string) []string {
	edges := m.neighbors(placeID)
	sort.Slice(edges, func(i, j int) bool { return edges[i].minutes < edges[j].minutes })
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, fmt.Sprintf("%s (%.0f min)", m.PlaceLabel(e.to), e.minutes))
	}
	return out
}

// VisibleFrom returns adjacent place IDs (including parent area and child rooms).
func (m *WorldMap) VisibleFrom(placeID string) []string {
	edges := m.neighbors(placeID)
	seen := make(map[string]bool)
	var out []string
	for _, e := range edges {
		if !seen[e.to] {
			seen[e.to] = true
			out = append(out, e.to)
		}
	}
	sort.Strings(out)
	return out
}
