package memory

import "github.com/f1yingbanana/kazusa-go/internal/markdown"

// Deprecated: compatibility layer matching kazusa-ref `memory/legacy.ts` for worlds
// still using the older `entities/` / `groups/` layout (`renown`, `known_by`, `groups`).

var defaultRenownByKind = map[string]string{
	"person":  "local",
	"concept": "known",
	"day":     "private",
	"story":   "private",
}

func defaultRenown(page markdown.Page) string {
	if page.Place {
		return "local"
	}
	if r, ok := defaultRenownByKind[page.Kind]; ok {
		return r
	}
	return "known"
}

var renownDepth = map[string]Depth{
	"private": DepthNone,
	"local":   DepthNone,
	"known":   DepthHeardOf,
	"famous":  DepthFamiliar,
}

var everyoneRenown = map[markdown.Level]string{
	markdown.LevelHeardOf: "known",
	markdown.LevelKnows:   "famous",
	markdown.LevelClose:   "famous",
}

type legacyAnchor struct {
	id    string
	depth Depth
	why   string
	exact bool
	group bool
}

func legacyChain(world *WorldModel, id string) map[string]bool {
	seen := make(map[string]bool)
	queue := []string{id}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if seen[next] {
			continue
		}
		seen[next] = true
		page, ok := world.Pages[next]
		if !ok {
			continue
		}
		if page.Frontmatter.Parent != "" {
			if resolved, ok := world.Resolve(page.Frontmatter.Parent); ok {
				queue = append(queue, resolved)
			}
		}
		for _, g := range page.Frontmatter.LegacyGroups {
			if resolved, ok := world.Resolve(g.Ref); ok {
				queue = append(queue, resolved)
			}
		}
	}
	return seen
}

func legacyAnchors(world *WorldModel, character markdown.Page) []legacyAnchor {
	var found []legacyAnchor
	for _, g := range character.Frontmatter.LegacyGroups {
		if id, ok := world.Resolve(g.Ref); ok {
			d := DepthFamiliar
			why := "in " + g.Ref
			if g.Level == markdown.LevelClose {
				d = DepthIntimate
				why = "close in " + g.Ref
			}
			found = append(found, legacyAnchor{
				id:    id,
				depth: d,
				why:   why,
				group: true,
			})
		}
	}
	if home, ok := world.Resolve(character.Frontmatter.Home); ok {
		homePage := world.Pages[home]
		if parent, ok := world.Resolve(homePage.Frontmatter.Parent); ok {
			found = append(found, legacyAnchor{
				id:    parent,
				depth: DepthIntimate,
				why:   "around their home",
			})
		} else {
			found = append(found, legacyAnchor{
				id:    home,
				depth: DepthIntimate,
				why:   "their home",
				exact: true,
			})
		}
	}
	return found
}

// legacyDepth computes a character's depth on a page in the older world layout.
func legacyDepth(world *WorldModel, characterID string, page markdown.Page, experience Knowledge) Knowledge {
	if len(page.Frontmatter.KnownBy) > 0 {
		for _, who := range page.Frontmatter.KnownBy {
			if who == characterID {
				return Knowledge{Depth: DepthIntimate, Why: "`known_by` names them"}
			}
		}
		return maxKnowledge(Knowledge{Depth: DepthNone, Why: "`known_by` does not name them"}, experience)
	}
	character, hasChar := world.Pages[characterID]
	written := page.Frontmatter.Renown
	if written == "" && page.Frontmatter.Everyone != "" {
		written = everyoneRenown[page.Frontmatter.Everyone]
	}
	renown := written
	if renown == "" {
		renown = defaultRenown(page)
	}
	if renown == "private" {
		if hasChar {
			if h, ok := world.Resolve(character.Frontmatter.Home); ok && h == page.ID {
				return Knowledge{Depth: DepthIntimate, Why: "they live here"}
			}
		}
		return maxKnowledge(Knowledge{Depth: DepthNone, Why: "private"}, experience)
	}
	why := "default renown " + renown
	if written != "" {
		why = "renown " + renown
	}
	best := maxKnowledge(Knowledge{Depth: renownDepth[renown], Why: why}, experience)
	if !hasChar {
		return best
	}
	reach := legacyChain(world, page.ID)
	nearest := ""
	if len(page.Frontmatter.LegacyGroups) > 0 {
		nearest, _ = world.Resolve(page.Frontmatter.LegacyGroups[0].Ref)
	}
	narrow := page.Frontmatter.Renown == "local" && nearest != ""
	for _, anchor := range legacyAnchors(world, character) {
		if narrow && anchor.id != nearest && anchor.id != page.ID {
			continue
		}
		hit := reach[anchor.id]
		if anchor.exact {
			hit = anchor.id == page.ID
		}
		if hit {
			k := Knowledge{Depth: anchor.depth, Why: anchor.why}
			if anchor.group {
				k.Through = anchor.id
			}
			best = maxKnowledge(best, k)
		}
	}
	return best
}
