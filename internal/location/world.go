package location

import (
	"fmt"
	"sort"
	"strings"
)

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
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].minutes != edges[j].minutes {
			return edges[i].minutes < edges[j].minutes
		}
		return edges[i].to < edges[j].to
	})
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
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		if !seen[e.to] {
			seen[e.to] = true
			out = append(out, e.to)
		}
	}
	sort.Strings(out)
	return out
}
