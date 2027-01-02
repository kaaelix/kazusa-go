package memory

import (
	"sort"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type WorldAudit struct {
	Counts            map[string]int `json:"counts"`
	AgentsWithoutCard []string       `json:"agentsWithoutCard"`
	KnowNobody        []string       `json:"knowNobody"`
	KnownByNobody     []string       `json:"knownByNobody"`
	SocialGroups      [][]string     `json:"socialGroups"`
	MapRoots          map[string]int `json:"mapRoots"`
	KnowNoPlaces      []string       `json:"knowNoPlaces"`
}

// AuditWorld is a 1:1 port of `auditWorld` in kazusa-ref `memory/audit.ts`.
func AuditWorld(
	wm *WorldModel,
	agents []string,
	personal func(agentID string) map[string]markdown.Page,
	systemAgent string,
) WorldAudit {
	var cast []string
	castSet := make(map[string]bool)
	for _, id := range agents {
		if id == systemAgent {
			continue
		}
		cast = append(cast, id)
		castSet[id] = true
	}

	counts := map[string]int{"agents": len(cast)}
	for _, p := range wm.Pages {
		counts[p.Kind]++
	}

	edges := make(map[string]map[string]bool, len(cast))
	for _, id := range cast {
		edges[id] = make(map[string]bool)
	}

	known := make(map[string]bool)
	knowNobody := make([]string, 0)
	knowNoPlaces := make([]string, 0)

	for _, id := range cast {
		own := personal(id)
		peopleCount := 0
		placesCount := 0
		for _, p := range own {
			if p.Kind == "person" {
				peopleCount++
				known[p.ID] = true
				if castSet[p.ID] {
					edges[id][p.ID] = true
					edges[p.ID][id] = true
				}
			}
			if p.Place || p.Frontmatter.PlaceID != "" {
				placesCount++
			}
		}
		if peopleCount == 0 {
			knowNobody = append(knowNobody, id)
		}
		if placesCount < 2 {
			knowNoPlaces = append(knowNoPlaces, id)
		}
	}

	seen := make(map[string]bool)
	groups := make([][]string, 0)
	for _, start := range cast {
		if seen[start] {
			continue
		}
		var group []string
		queue := []string{start}
		for len(queue) > 0 {
			next := queue[len(queue)-1]
			queue = queue[:len(queue)-1]
			if seen[next] {
				continue
			}
			seen[next] = true
			group = append(group, next)
			nbs := make([]string, 0, len(edges[next]))
			for nb := range edges[next] {
				if !seen[nb] {
					nbs = append(nbs, nb)
				}
			}
			sort.Strings(nbs)
			queue = append(queue, nbs...)
		}
		groups = append(groups, group)
	}
	sort.Slice(groups, func(i, j int) bool {
		return len(groups[i]) > len(groups[j])
	})

	mapRoots := make(map[string]int)
	for _, p := range wm.Pages {
		if !p.Place && p.Frontmatter.PlaceID == "" {
			continue
		}
		root := p
		passed := make(map[string]bool)
		for root.Frontmatter.Parent != "" && !passed[root.ID] {
			passed[root.ID] = true
			up, ok := wm.Pages[root.Frontmatter.Parent]
			if !ok {
				break
			}
			root = up
		}
		mapRoots[root.ID]++
	}

	withoutCard := make([]string, 0)
	knownByNobody := make([]string, 0)
	for _, id := range cast {
		if p, ok := wm.Pages[id]; !ok || p.Kind != "person" {
			withoutCard = append(withoutCard, id)
		}
		if !known[id] {
			knownByNobody = append(knownByNobody, id)
		}
	}

	return WorldAudit{
		Counts:            counts,
		AgentsWithoutCard: withoutCard,
		KnowNobody:        knowNobody,
		KnownByNobody:     knownByNobody,
		SocialGroups:      groups,
		MapRoots:          mapRoots,
		KnowNoPlaces:      knowNoPlaces,
	}
}
