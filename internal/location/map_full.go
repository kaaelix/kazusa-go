package location

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"gopkg.in/yaml.v3"
)

// WalkMode is the implicit travel mode between a place and its parent area.
const WalkMode = "walk"

// MapProblem reports something wrong with the map that `BuildMap` worked around.
type MapProblem struct {
	Place   string `json:"place,omitempty"`
	Message string `json:"message"`
}

// Place is the full parsed representation of a place page (`location/map.ts`).
type Place struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Aliases      []string              `json:"aliases"`
	Parent       string                `json:"parent,omitempty"`
	Summary      string                `json:"summary"`
	EntryMinutes float64               `json:"entryMinutes"`
	Connections  []markdown.Connection `json:"connections"`
	Map          *markdown.MapCoord    `json:"map,omitempty"`
	Backdrop     string                `json:"backdrop,omitempty"`
	BodyMarkdown string                `json:"bodyMarkdown"`
}

// GraphEdge is a directed edge in `FullWorldMap`.
type GraphEdge struct {
	To   string
	Ways []markdown.Way
}

// RouteLeg is one step along a `Route`.
type RouteLeg struct {
	PlaceID string
	Ways    []markdown.Way
}

// Route is the shortest usual-minutes path between two places.
type Route struct {
	From    string
	To      string
	Legs    []RouteLeg
	Minutes float64
}

// FullWorldMap mirrors `WorldMap` in kazusa-ref `location/map.ts`.
type FullWorldMap struct {
	Places   map[string]Place
	Order    []string
	Children map[string][]string
	Edges    map[string][]GraphEdge
	Problems []MapProblem
	Names    map[string]string
}

var (
	reH1Opening   = regexp.MustCompile(`^#(?:[ \t][^\n]*)?\n+`)
	reH2Split     = regexp.MustCompile(`(?m)^## `)
	reBacktickID  = regexp.MustCompile("`([^`]+)`")
	reFirstDot    = regexp.MustCompile(`^(.+?[.!?。！？])(?:\s|$)`)
	reCollapseWS  = regexp.MustCompile(`\s+`)
)

func firstSentenceText(s string) string {
	flat := strings.TrimSpace(reCollapseWS.ReplaceAllString(s, " "))
	if flat == "" {
		return ""
	}
	if m := reFirstDot.FindStringSubmatch(flat); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return flat
}

func openingOf(body string) string {
	trimmed := reH1Opening.ReplaceAllString(body, "")
	parts := reH2Split.Split(trimmed, 2)
	return strings.TrimSpace(parts[0])
}

// ParsePlace parses a World Wiki place Markdown file (`location/map.ts`).
func ParsePlace(text string) (Place, error) {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	fmMatch := reOpeningFM.FindStringSubmatchIndex(norm)
	if fmMatch == nil {
		return Place{}, fmt.Errorf("missing YAML front matter")
	}
	fmRaw := norm[fmMatch[2]:fmMatch[3]]
	body := strings.TrimSpace(norm[fmMatch[1]:])

	var raw map[string]any
	if err := yaml.Unmarshal([]byte(fmRaw), &raw); err != nil {
		return Place{}, err
	}
	if raw == nil {
		return Place{}, fmt.Errorf("empty front matter")
	}

	placeID, _ := raw["place_id"].(string)
	placeID = strings.TrimSpace(placeID)
	if !IsValidPlaceID(placeID) {
		return Place{}, fmt.Errorf("invalid place_id %q", placeID)
	}
	name, _ := raw["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return Place{}, fmt.Errorf("missing place name")
	}
	aliases := []string{}
	if list, ok := raw["aliases"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					aliases = append(aliases, t)
				}
			}
		}
	}
	parent := ""
	if p, ok := raw["parent"].(string); ok {
		p = strings.TrimSpace(p)
		if p != "" && !IsValidPlaceID(p) {
			return Place{}, fmt.Errorf("invalid parent %q", p)
		}
		parent = p
	}
	summary := ""
	if s, ok := raw["summary"].(string); ok {
		summary = strings.TrimSpace(s)
	}
	if summary == "" {
		summary = firstSentenceText(openingOf(body))
	}
	entryMinutes := 1.0
	if v, ok := raw["entry_minutes"]; ok && v != nil {
		f, ok := toFloat(v)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return Place{}, fmt.Errorf("invalid entry_minutes %v", v)
		}
		entryMinutes = f
	}
	var mapCoord *markdown.MapCoord
	if mc, ok := raw["map"].(map[string]any); ok {
		x, okX := toFloat(mc["x"])
		y, okY := toFloat(mc["y"])
		if okX && okY && !math.IsNaN(x) && !math.IsInf(x, 0) && !math.IsNaN(y) && !math.IsInf(y, 0) {
			plane := ""
			validPlane := true
			if rawPlane, hasPlane := mc["plane"]; hasPlane && rawPlane != nil {
				if pl, ok := rawPlane.(string); ok {
					plane = strings.TrimSpace(pl)
					if plane == "" {
						validPlane = false
					}
				} else {
					validPlane = false
				}
			}
			if validPlane {
				mapCoord = &markdown.MapCoord{Plane: plane, X: x, Y: y}
			}
		}
	}
	backdrop := ""
	if bd, exists := raw["backdrop"]; exists && bd != nil {
		if s, ok := bd.(string); ok {
			backdrop = strings.TrimSpace(s)
		} else {
			backdrop = fmt.Sprintf("%v", bd)
		}
	}
	connections := []markdown.Connection{}
	if cl, ok := raw["connections"].([]any); ok {
		for _, item := range cl {
			cm, ok := item.(map[string]any)
			if !ok {
				return Place{}, fmt.Errorf("connection must be a mapping")
			}
			to, _ := cm["to"].(string)
			to = strings.TrimSpace(to)
			if !IsValidPlaceID(to) {
				return Place{}, fmt.Errorf("invalid connection target %q", to)
			}
			rawWays, ok := cm["ways"].([]any)
			if !ok || len(rawWays) == 0 {
				return Place{}, fmt.Errorf("connection to %s requires at least one way", to)
			}
			ways := make([]markdown.Way, 0, len(rawWays))
			for _, rw := range rawWays {
				wm, ok := rw.(map[string]any)
				if !ok {
					return Place{}, fmt.Errorf("way must be a mapping")
				}
				by, _ := wm["by"].(string)
				by = strings.TrimSpace(by)
				mins, okM := toFloat(wm["minutes"])
				if by == "" || !okM || mins < 0 {
					return Place{}, fmt.Errorf("invalid way on connection to %s", to)
				}
				ways = append(ways, markdown.Way{By: by, Minutes: mins})
			}
			note, _ := cm["note"].(string)
			connections = append(connections, markdown.Connection{
				To:   to,
				Ways: ways,
				Note: strings.TrimSpace(note),
			})
		}
	}

	return Place{
		ID:           placeID,
		Name:         name,
		Aliases:      aliases,
		Parent:       parent,
		Summary:      summary,
		EntryMinutes: entryMinutes,
		Connections:  connections,
		Map:          mapCoord,
		Backdrop:     backdrop,
		BodyMarkdown: body,
	}, nil
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	}
	return 0, false
}

// BuildMap mirrors `buildMap` in kazusa-ref `location/map.ts`.
func BuildMap(list []Place, backdrops map[string]bool) *FullWorldMap {
	var problems []MapProblem
	places := make(map[string]Place, len(list))
	keys := make([]string, 0, len(list))
	for _, p := range list {
		if _, dup := places[p.ID]; dup {
			problems = append(problems, MapProblem{
				Place:   p.ID,
				Message: fmt.Sprintf("two pages say `place_id: %s`; only the first is used", p.ID),
			})
			continue
		}
		places[p.ID] = p
		keys = append(keys, p.ID)
	}
	for _, id := range keys {
		p := places[id]
		if p.Parent != "" {
			if _, ok := places[p.Parent]; !ok {
				problems = append(problems, MapProblem{
					Place:   id,
					Message: fmt.Sprintf("unknown parent %s, so it's at top level for now", p.Parent),
				})
				p.Parent = ""
				places[id] = p
			}
		}
	}
	for _, id := range keys {
		p := places[id]
		if p.Backdrop == "" || (backdrops != nil && backdrops[p.Backdrop]) {
			continue
		}
		problems = append(problems, MapProblem{
			Place:   id,
			Message: fmt.Sprintf("backdrop %s isn't a set in shared/backdrops (a folder with a picture), so it uses its area's for now", p.Backdrop),
		})
		p.Backdrop = ""
		places[id] = p
	}
	for _, id := range keys {
		seen := map[string]bool{id: true}
		for up := places[id].Parent; up != ""; up = places[up].Parent {
			if up == id {
				p := places[id]
				problems = append(problems, MapProblem{
					Place:   id,
					Message: fmt.Sprintf("parent cycle through %s, so it's at top level for now", p.Parent),
				})
				p.Parent = ""
				places[id] = p
				break
			}
			if seen[up] {
				break
			}
			seen[up] = true
		}
	}

	edges := make(map[string][]GraphEdge, len(places))
	link := func(from, to string, ways []markdown.Way) {
		edges[from] = append(edges[from], GraphEdge{To: to, Ways: ways})
	}
	declared := make(map[string]bool)
	for _, id := range keys {
		p := places[id]
		if p.Parent != "" {
			ways := []markdown.Way{{By: WalkMode, Minutes: p.EntryMinutes}}
			link(p.ID, p.Parent, ways)
			link(p.Parent, p.ID, ways)
		}
		kept := make([]markdown.Connection, 0, len(p.Connections))
		for _, c := range p.Connections {
			a, b := p.ID, c.To
			if a > b {
				a, b = b, a
			}
			pair := a + "~" + b
			prob := ""
			if _, ok := places[c.To]; !ok {
				prob = fmt.Sprintf("connection to unknown %s is left out", c.To)
			} else if c.To == p.ID {
				prob = "connection to itself is left out"
			} else if declared[pair] {
				prob = fmt.Sprintf("connection to %s is declared on both pages; only the first is used", c.To)
			}
			if prob != "" {
				problems = append(problems, MapProblem{Place: p.ID, Message: prob})
				continue
			}
			declared[pair] = true
			kept = append(kept, c)
			link(p.ID, c.To, c.Ways)
			link(c.To, p.ID, c.Ways)
		}
		if len(kept) != len(p.Connections) {
			p.Connections = kept
			places[id] = p
		}
	}

	// Connected components check.
	var groups [][]string
	grouped := make(map[string]bool)
	for _, start := range keys {
		if grouped[start] {
			continue
		}
		var group []string
		stack := []string{start}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if grouped[n] {
				continue
			}
			grouped[n] = true
			group = append(group, n)
			for _, e := range edges[n] {
				stack = append(stack, e.To)
			}
		}
		groups = append(groups, group)
	}
	if len(groups) > 1 {
		sort.SliceStable(groups, func(i, j int) bool { return len(groups[i]) > len(groups[j]) })
		parts := make([]string, len(groups))
		for i, g := range groups {
			parts[i] = "[" + strings.Join(g, ", ") + "]"
		}
		problems = append(problems, MapProblem{
			Message: fmt.Sprintf("the map is %d separate parts with no way between them, so nobody can travel from one to another until the smaller parts get a `parent` or a connection: %s", len(groups), strings.Join(parts, " ")),
		})
	}

	children := make(map[string][]string)
	var roots []string
	for _, id := range keys {
		p := places[id]
		if p.Parent == "" {
			roots = append(roots, id)
		} else {
			children[p.Parent] = append(children[p.Parent], id)
		}
	}
	byName := func(ids []string) {
		sort.Slice(ids, func(i, j int) bool {
			ni, nj := strings.ToLower(places[ids[i]].Name), strings.ToLower(places[ids[j]].Name)
			if ni != nj {
				return ni < nj
			}
			return strings.ToLower(ids[i]) < strings.ToLower(ids[j])
		})
	}
	for _, list := range children {
		byName(list)
	}
	byName(roots)
	var order []string
	var visit func(id string)
	visit = func(id string) {
		order = append(order, id)
		for _, ch := range children[id] {
			visit(ch)
		}
	}
	for _, r := range roots {
		visit(r)
	}

	return &FullWorldMap{
		Places:   places,
		Order:    order,
		Children: children,
		Edges:    edges,
		Problems: problems,
	}
}

// RoutesFromFull runs Dijkstra on usual minutes from `from` to every reachable place.
func (m *FullWorldMap) RoutesFromFull(from string) map[string]Route {
	dist := map[string]float64{from: 0}
	type prevStep struct {
		from string
		edge GraphEdge
	}
	prev := map[string]prevStep{}
	done := map[string]bool{}
	for {
		next := ""
		best := math.Inf(1)
		for id, mins := range dist {
			if done[id] {
				continue
			}
			if next == "" || mins < best || (mins == best && id < next) {
				next = id
				best = mins
			}
		}
		if next == "" {
			break
		}
		done[next] = true
		for _, e := range m.Edges[next] {
			if done[e.To] {
				continue
			}
			mins := dist[next] + e.Ways[0].Minutes
			if old, ok := dist[e.To]; !ok || mins < old {
				dist[e.To] = mins
				prev[e.To] = prevStep{from: next, edge: e}
			}
		}
	}
	routes := make(map[string]Route, len(dist))
	for to, mins := range dist {
		var legs []RouteLeg
		for at := to; at != from; {
			st := prev[at]
			legs = append([]RouteLeg{{PlaceID: at, Ways: st.edge.Ways}}, legs...)
			at = st.from
		}
		routes[to] = Route{From: from, To: to, Legs: legs, Minutes: mins}
	}
	return routes
}

// RouteBetweenFull returns the shortest route or an error if disconnected.
func (m *FullWorldMap) RouteBetweenFull(from, to string) (Route, error) {
	r, ok := m.RoutesFromFull(from)[to]
	if !ok {
		return Route{}, fmt.Errorf("No route from %s to %s.", from, to)
	}
	return r, nil
}

// DescribeTravelRoute mirrors `describeTravel` in kazusa-ref `location/map.ts`.
func DescribeTravelRoute(route Route) string {
	usual := route.Minutes
	modeSeen := map[string]bool{}
	var modes []string
	altSeen := map[string]bool{}
	var altModes []string
	for _, leg := range route.Legs {
		by := leg.Ways[0].By
		if by != WalkMode && !modeSeen[by] {
			modeSeen[by] = true
			modes = append(modes, by)
		}
		for _, w := range leg.Ways[1:] {
			if !altSeen[w.By] {
				altSeen[w.By] = true
				altModes = append(altModes, w.By)
			}
		}
	}
	type alt struct {
		by      string
		minutes float64
	}
	var alternatives []alt
	for _, by := range altModes {
		sum := 0.0
		for _, leg := range route.Legs {
			picked := leg.Ways[0]
			for _, w := range leg.Ways {
				if w.By == by {
					picked = w
					break
				}
			}
			sum += picked.Minutes
		}
		if usual > 0 && sum <= usual*0.75 {
			alternatives = append(alternatives, alt{by: by, minutes: sum})
		}
	}
	text := fmt.Sprintf("%d min", int(math.Round(usual)))
	if len(modes) > 0 {
		text += fmt.Sprintf(" (by %s)", strings.Join(modes, ", "))
	} else if len(alternatives) > 0 {
		text += " on foot"
	}
	for _, a := range alternatives {
		text += fmt.Sprintf(", %d by %s", int(math.Round(a.minutes)), a.by)
	}
	return text
}

// Ancestors returns containing area ids, innermost first.
func (m *FullWorldMap) Ancestors(id string) []string {
	var chain []string
	for up := m.Places[id].Parent; up != ""; up = m.Places[up].Parent {
		chain = append(chain, up)
	}
	return chain
}

// BackdropOf returns the backdrop set a place uses: its own or nearest ancestor's.
func (m *FullWorldMap) BackdropOf(id string) string {
	if own := m.Places[id].Backdrop; own != "" {
		return own
	}
	for _, up := range m.Ancestors(id) {
		if bd := m.Places[up].Backdrop; bd != "" {
			return bd
		}
	}
	return ""
}

// PlaceLabelFull formats `Name \`id\` (Area › Outer)`.
func (m *FullWorldMap) PlaceLabelFull(id string) string {
	name := id
	if p, ok := m.Places[id]; ok && p.Name != "" {
		name = p.Name
	}
	anc := m.Ancestors(id)
	if len(anc) == 0 {
		return fmt.Sprintf("%s `%s`", name, id)
	}
	names := make([]string, len(anc))
	for i, up := range anc {
		names[i] = m.Places[up].Name
	}
	return fmt.Sprintf("%s `%s` (%s)", name, id, strings.Join(names, " › "))
}

// ResolvePlaceFull mirrors `resolvePlace` in kazusa-ref `location/map.ts`.
func (m *FullWorldMap) ResolvePlaceFull(text string) (Place, bool) {
	wanted := strings.ToLower(strings.TrimSpace(text))
	if p, ok := m.Places[wanted]; ok {
		return p, true
	}
	if match := reBacktickID.FindStringSubmatch(wanted); len(match) == 2 {
		if p, ok := m.Places[match[1]]; ok {
			return p, true
		}
	}
	for _, id := range m.Order {
		p := m.Places[id]
		if strings.ToLower(p.Name) == wanted {
			return p, true
		}
		for _, a := range p.Aliases {
			if strings.ToLower(a) == wanted {
				return p, true
			}
		}
	}
	return Place{}, false
}

// VisibleFromFull mirrors `visibleFrom` in kazusa-ref `location/map.ts`.
func (m *FullWorldMap) VisibleFromFull(from string) []string {
	p, ok := m.Places[from]
	if !ok {
		return []string{}
	}
	seen := map[string]bool{}
	out := make([]string, 0)
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if p.Parent != "" {
		add(p.Parent)
	}
	for _, c := range m.Children[from] {
		add(c)
	}
	if p.Parent != "" {
		for _, sib := range m.Children[p.Parent] {
			if sib != from {
				add(sib)
			}
		}
	}
	for _, e := range m.Edges[from] {
		add(e.To)
	}
	return out
}

// RenderTravelTimes mirrors `renderTravelTimes` in kazusa-ref `location/map.ts`.
func (m *FullWorldMap) RenderTravelTimes(from string, ids []string, limit int) string {
	routes := m.RoutesFromFull(from)
	var reachable []string
	for _, id := range ids {
		if _, ok := routes[id]; ok {
			reachable = append(reachable, id)
		}
	}
	sort.Slice(reachable, func(i, j int) bool {
		a, b := routes[reachable[i]].Minutes, routes[reachable[j]].Minutes
		if a != b {
			return a < b
		}
		return reachable[i] < reachable[j]
	})
	if limit >= 0 && len(reachable) > limit {
		reachable = reachable[:limit]
	}
	parts := make([]string, len(reachable))
	for i, id := range reachable {
		parts[i] = fmt.Sprintf("%s `%s` %s", m.Places[id].Name, id, DescribeTravelRoute(routes[id]))
	}
	return strings.Join(parts, "; ")
}
