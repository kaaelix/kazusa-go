package memory

import (
	"regexp"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type Depth string

const (
	DepthNone     Depth = "none"
	DepthHeardOf  Depth = "heard of"
	DepthFamiliar Depth = "familiar"
	DepthIntimate Depth = "intimate"
)

var Depths = []Depth{DepthNone, DepthHeardOf, DepthFamiliar, DepthIntimate}

var depthOrder = map[Depth]int{
	DepthNone:     0,
	DepthHeardOf:  1,
	DepthFamiliar: 2,
	DepthIntimate: 3,
}

var levelOrder = map[markdown.Level]int{
	markdown.LevelHeardOf: 0,
	markdown.LevelKnows:   1,
	markdown.LevelClose:   2,
}

var LevelDepth = map[markdown.Level]Depth{
	markdown.LevelHeardOf: DepthHeardOf,
	markdown.LevelKnows:   DepthFamiliar,
	markdown.LevelClose:   DepthIntimate,
}

type Knowledge struct {
	Depth   Depth  `json:"depth"`
	Why     string `json:"why"`
	Through string `json:"through,omitempty"`
}

// DuplicateID records two pages that share the same id (only the last is reachable).
type DuplicateID struct {
	ID     string
	First  string
	Second string
}

// AliasCollision records a normalized name/alias claimed by more than one page.
type AliasCollision struct {
	Alias  string
	Owners []string
}

func maxKnowledge(a, b Knowledge) Knowledge {
	if depthOrder[b.Depth] > depthOrder[a.Depth] {
		return b
	}
	return a
}

func higherLevel(a markdown.Level, hasA bool, b markdown.Level) markdown.Level {
	if hasA && levelOrder[a] >= levelOrder[b] {
		return a
	}
	return b
}

var legacyFolderRe = regexp.MustCompile(`^(entities|groups)/`)

// WorldModel indexes parsed World Wiki pages for fast O(1) knowledge, group & alias lookups.
// Full port of kazusa-ref `memory/knowledge.ts`.
type WorldModel struct {
	Pages      map[string]markdown.Page
	order      []string
	names      map[string][]string
	nameOrder  []string
	Duplicates []DuplicateID

	upgradedCached bool
	isUpgraded     bool
	homesCached    bool
	homesSet       map[string]bool
}

func NewWorldModel(pages []markdown.Page) *WorldModel {
	wm := &WorldModel{
		Pages: make(map[string]markdown.Page, len(pages)),
		names: make(map[string][]string),
	}
	for _, p := range pages {
		if other, exists := wm.Pages[p.ID]; exists {
			wm.Duplicates = append(wm.Duplicates, DuplicateID{
				ID:     p.ID,
				First:  other.Kind,
				Second: p.Kind,
			})
		} else {
			wm.order = append(wm.order, p.ID)
		}
		wm.Pages[p.ID] = p
	}
	for _, id := range wm.order {
		p := wm.Pages[id]
		allNames := make([]string, 0, 2+len(p.Aliases))
		allNames = append(allNames, p.ID, p.Name)
		allNames = append(allNames, p.Aliases...)
		for _, n := range allNames {
			k := normalizeRef(n)
			if k == "" {
				continue
			}
			owners, exists := wm.names[k]
			if !exists {
				wm.nameOrder = append(wm.nameOrder, k)
			}
			dup := false
			for _, o := range owners {
				if o == p.ID {
					dup = true
					break
				}
			}
			if !dup {
				wm.names[k] = append(owners, p.ID)
			}
		}
	}
	return wm
}

func normalizeRef(s string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.ToLower(s), "user:"))
}

// Resolve returns a page id from an id, name, or alias; the first owner if several.
func (w *WorldModel) Resolve(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}
	if _, ok := w.Pages[ref]; ok {
		return ref, true
	}
	k := normalizeRef(ref)
	if _, ok := w.Pages[k]; ok {
		return k, true
	}
	if owners := w.names[k]; len(owners) > 0 {
		return owners[0], true
	}
	return "", false
}

// Upgraded reports whether the world uses the two-folder layout (`characters/` and `concepts/`).
func (w *WorldModel) Upgraded() bool {
	if w.upgradedCached {
		return w.isUpgraded
	}
	w.isUpgraded = true
	for _, p := range w.Pages {
		if legacyFolderRe.MatchString(p.RelPath) {
			w.isUpgraded = false
			break
		}
	}
	w.upgradedCached = true
	return w.isUpgraded
}

// Group resolves ref when it names a group page (`group: true`).
func (w *WorldModel) Group(ref string) (string, bool) {
	id, ok := w.Resolve(ref)
	if !ok {
		return "", false
	}
	if p, ok := w.Pages[id]; ok && p.Group {
		return id, true
	}
	return "", false
}

// Collisions returns all normalized names/aliases claimed by more than one page.
func (w *WorldModel) Collisions() []AliasCollision {
	out := make([]AliasCollision, 0)
	for _, key := range w.nameOrder {
		owners := w.names[key]
		if len(owners) > 1 {
			out = append(out, AliasCollision{
				Alias:  key,
				Owners: append([]string(nil), owners...),
			})
		}
	}
	return out
}

// Chain returns the page and every place it sits in. Only a place has an area;
// an older world also reads `parent` on its other pages.
func (w *WorldModel) Chain(id string) map[string]bool {
	seen := make(map[string]bool)
	next := id
	for next != "" && !seen[next] {
		seen[next] = true
		p, ok := w.Pages[next]
		if !ok {
			break
		}
		if p.Place || !w.Upgraded() {
			if parentID, ok := w.Resolve(p.Frontmatter.Parent); ok {
				next = parentID
				continue
			}
		}
		next = ""
	}
	return seen
}

// Memberships returns the groups a character is in (`in`), by page id, and how closely.
// Keeps the closer level when a group is named twice (e.g. by id and alias).
func (w *WorldModel) Memberships(person markdown.Page) map[string]markdown.Level {
	groups := make(map[string]markdown.Level)
	if !w.Upgraded() {
		for _, g := range person.Frontmatter.LegacyGroups {
			if id, ok := w.Resolve(g.Ref); ok {
				prev, has := groups[id]
				groups[id] = higherLevel(prev, has, g.Level)
			}
		}
		return groups
	}
	for _, g := range person.Frontmatter.In {
		if id, ok := w.Group(g.Ref); ok {
			prev, has := groups[id]
			groups[id] = higherLevel(prev, has, g.Level)
		}
	}
	return groups
}

// Homes returns every page id someone lives in.
func (w *WorldModel) Homes() map[string]bool {
	if w.homesCached {
		return w.homesSet
	}
	homes := make(map[string]bool)
	for _, p := range w.Pages {
		if id, ok := w.Resolve(p.Frontmatter.Home); ok {
			homes[id] = true
		}
	}
	w.homesSet = homes
	w.homesCached = true
	return homes
}

// Members returns the ids of all characters in the given group (in page insertion order).
func (w *WorldModel) Members(groupID string) []string {
	out := make([]string, 0)
	for _, id := range w.order {
		p := w.Pages[id]
		if p.Kind != "person" {
			continue
		}
		if _, ok := w.Memberships(p)[groupID]; ok {
			out = append(out, p.ID)
		}
	}
	return out
}

// Depth computes how deeply characterID knows pageID, matching kazusa-ref `WorldModel.depth`.
// `experienced` is true when the character has a personal wiki page with this id.
func (w *WorldModel) Depth(characterID, pageID string, experienced bool) Knowledge {
	if characterID == pageID {
		return Knowledge{Depth: DepthIntimate, Why: "this is them"}
	}
	best := Knowledge{Depth: DepthNone, Why: "nothing connects them to it"}
	if experienced {
		best = Knowledge{Depth: DepthFamiliar, Why: "they have their own page on it"}
	}
	page, ok := w.Pages[pageID]
	if !ok {
		return best
	}
	if !w.Upgraded() {
		return legacyDepth(w, characterID, page, best)
	}
	if page.Frontmatter.Everyone != "" {
		if d, ok := LevelDepth[page.Frontmatter.Everyone]; ok {
			best = maxKnowledge(best, Knowledge{Depth: d, Why: "known to everyone"})
		}
	}
	character, hasChar := w.Pages[characterID]
	if !hasChar {
		return best
	}
	mine := w.Memberships(character)
	applyGroup := func(groupID string, hasGroup bool, ref string, level markdown.Level) {
		if !hasGroup {
			return
		}
		involved, ok := mine[groupID]
		if !ok {
			return
		}
		reach := involved
		if levelOrder[level] < levelOrder[involved] {
			reach = level
		}
		name := ref
		if gp, ok := w.Pages[groupID]; ok && gp.Name != "" {
			name = gp.Name
		}
		best = maxKnowledge(best, Knowledge{
			Depth:   LevelDepth[reach],
			Why:     "in " + name,
			Through: groupID,
		})
	}

	// Through each entry in `known`: either an individual named directly or a group they belong to.
	for _, entry := range page.Frontmatter.Known {
		targetID, ok := w.Resolve(entry.Ref)
		if !ok {
			continue
		}
		target, hasTarget := w.Pages[targetID]
		if targetID == characterID && hasTarget && target.Kind == "person" {
			best = maxKnowledge(best, Knowledge{
				Depth: LevelDepth[entry.Level],
				Why:   "known directly",
			})
		}
		if hasTarget && target.Group {
			applyGroup(targetID, true, entry.Ref, entry.Level)
		}
	}

	// A character's own groups know them as closely as they are in it.
	if page.Kind == "person" {
		for _, entry := range page.Frontmatter.In {
			gid, ok := w.Group(entry.Ref)
			applyGroup(gid, ok, entry.Ref, entry.Level)
		}
	}

	// A group they're in: as close as they are in it.
	if own, ok := mine[pageID]; ok {
		best = maxKnowledge(best, Knowledge{
			Depth: LevelDepth[own],
			Why:   "they are in it",
		})
	}

	// Their home, and all around it (excluding someone else's private home).
	homeID, hasHome := w.Resolve(character.Frontmatter.Home)
	if hasHome {
		if homeID == pageID {
			best = maxKnowledge(best, Knowledge{Depth: DepthIntimate, Why: "their home"})
		} else {
			aroundID, hasAround := w.Resolve(w.Pages[homeID].Frontmatter.Parent)
			if hasAround && w.Chain(pageID)[aroundID] {
				isPrivateOtherHome := w.Homes()[pageID] && !homePubliclyKnown(w, page)
				if !isPrivateOtherHome {
					best = maxKnowledge(best, Knowledge{Depth: DepthIntimate, Why: "around their home"})
				}
			}
		}
	}

	return best
}

func homePubliclyKnown(w *WorldModel, page markdown.Page) bool {
	if page.Frontmatter.Everyone == markdown.LevelKnows || page.Frontmatter.Everyone == markdown.LevelClose {
		return true
	}
	for _, entry := range page.Frontmatter.Known {
		if _, isGroup := w.Group(entry.Ref); isGroup {
			if entry.Level == markdown.LevelKnows || entry.Level == markdown.LevelClose {
				return true
			}
		}
	}
	return false
}

// KnowledgeOf is a convenience wrapper for Depth(viewerID, targetID, false).
func (w *WorldModel) KnowledgeOf(viewerID, targetID string) Knowledge {
	return w.Depth(viewerID, targetID, false)
}

// Footprint summarizes how much of the world one character knows.
func (w *WorldModel) Footprint(characterID string, experienced map[string]bool) map[Depth][]string {
	fp := map[Depth][]string{
		DepthNone:     {},
		DepthHeardOf:  {},
		DepthFamiliar: {},
		DepthIntimate: {},
	}
	for _, id := range w.order {
		if id == characterID {
			continue
		}
		d := w.Depth(characterID, id, experienced[id]).Depth
		fp[d] = append(fp[d], id)
	}
	return fp
}
