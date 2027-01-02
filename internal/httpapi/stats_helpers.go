package httpapi

import (
	"fmt"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
)

func (s *Server) isPersonID(id string) bool {
	if id == "" || strings.HasPrefix(id, "user:") || core.IsGuest(id) {
		return false
	}
	if _, ok := s.castRosterMap()[id]; ok {
		return true
	}
	_, ok := s.store.GetCharacter(id)
	return ok
}

// towardThem mirrors `towardThem` in kazusa-ref `stats/register.ts:203-206`.
func (s *Server) towardThem(holder string, ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || id == holder || seen[id] || !s.isPersonID(id) {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// pageName resolves a world wiki entity/place ID to its display name (`memory.pageName(id) ?? id`).
func (s *Server) pageName(ref string) string {
	if ref == "" {
		return ""
	}
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		wm := mi.World()
		if id, ok := wm.Resolve(ref); ok {
			if pg, ok := wm.Pages[id]; ok && pg.Name != "" {
				return pg.Name
			}
		}
		if pg, ok := wm.Pages[ref]; ok && pg.Name != "" {
			return pg.Name
		}
	}
	return s.actorName(ref)
}

// StopStoriesRunner stops the background stories ticker cleanly on server shutdown.
func (s *Server) StopStoriesRunner() {
	s.storiesMu.Lock()
	r := s.storiesRunner
	s.storiesRunner = nil
	s.storiesMu.Unlock()
	if r != nil {
		r.Stop()
	}
}

// characterOutfitsUnified returns a character's non-usual outfits using DeclaredOutfits first,
// falling back to scene portraits (shared between GET /kazusa/stats and statsCatalogFor).
func (s *Server) characterOutfitsUnified(id string) []stats.ChoiceValue {
	ws := s.safeWorkspaceDir(id)
	if ws == "" {
		return nil
	}
	declared := stickers.DeclaredOutfits(ws)
	if len(declared) > 0 {
		names := make([]string, 0, len(declared))
		for k := range declared {
			names = append(names, k)
		}
		sort.Strings(names)
		out := make([]stats.ChoiceValue, 0, len(names))
		for _, k := range names {
			out = append(out, stats.ChoiceValue{Name: k, Description: declared[k]})
		}
		return out
	}
	m := scene.ReadPortraits(ws)
	seen := map[string]bool{}
	for _, pf := range m.Portraits {
		if pf.Outfit != "" {
			seen[pf.Outfit] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]stats.ChoiceValue, 0, len(names))
	for _, k := range names {
		out = append(out, stats.ChoiceValue{Name: k})
	}
	return out
}

func (s *Server) setStatValue(subject, name, toward string, value any, by string) error {
	_, err := s.setStatValueRec(subject, name, toward, value, by)
	return err
}

func (s *Server) setStatValueRec(subject, name, toward string, value any, by string) (stats.FullRecord, error) {
	if strings.TrimSpace(name) == "" {
		return stats.FullRecord{}, fmt.Errorf("name is required")
	}
	name = strings.TrimSpace(name)
	subject = strings.TrimSpace(subject)
	toward = strings.TrimSpace(toward)
	isWorld := subject == "" || subject == stats.WorldKey
	if subject == "" {
		subject = stats.WorldKey
	}
	if !isWorld && !s.isPersonID(subject) {
		return stats.FullRecord{}, fmt.Errorf("unknown character %q", subject)
	}

	cat := s.sharedStatsCatalog().Read()
	if !isWorld {
		cat = stats.StatsOf(cat, s.characterOutfitsUnified(subject))
	}
	var def *stats.StatDef
	for i := range cat {
		if cat[i].Name == name {
			def = &cat[i]
			break
		}
	}
	if def == nil {
		if name == stats.Outfit {
			return stats.FullRecord{}, fmt.Errorf("They have no outfits besides their usual clothes.")
		}
		return stats.FullRecord{}, fmt.Errorf("Unknown state: %s", name)
	}
	if def.On == "world" && !isWorld {
		return stats.FullRecord{}, fmt.Errorf("%s is a world state.", name)
	}
	if def.On == "character" && isWorld {
		return stats.FullRecord{}, fmt.Errorf("%s needs a characterId.", name)
	}
	if def.On == "pair" && (isWorld || toward == "") {
		return stats.FullRecord{}, fmt.Errorf("%s needs both characterId and toward.", name)
	}
	if def.On == "pair" && toward == subject {
		return stats.FullRecord{}, fmt.Errorf("%s cannot point toward %s itself.", name, subject)
	}
	if def.On == "pair" && !s.isPersonID(toward) {
		return stats.FullRecord{}, fmt.Errorf("unknown character %q", toward)
	}
	if def.On != "pair" && toward != "" {
		return stats.FullRecord{}, fmt.Errorf("%s is not a pair state.", name)
	}
	coerced := value
	if value != nil {
		v, ok := stats.CoerceStat(*def, value)
		if !ok {
			if def.Kind == "number" {
				return stats.FullRecord{}, fmt.Errorf("%s expects a number between %g and %g.", name, def.Min, def.Max)
			}
			return stats.FullRecord{}, fmt.Errorf("Invalid value %v for %s.", value, name)
		}
		coerced = v
	}

	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	var rec stats.FullRecord
	s.store.GetAgentJSON(subject, "stats", &rec)
	var ep *stats.StatEntry
	if value != nil {
		e := stats.StatEntry{Value: coerced, At: s.currentSimMS(), By: by}
		ep = &e
	}
	updated := stats.WithEntry(&rec, stats.StatTarget{Name: name, Toward: toward}, ep)
	if err := s.store.SetAgentJSON(subject, "stats", updated); err != nil {
		return stats.FullRecord{}, err
	}
	payload := map[string]any{"record": updated}
	if !isWorld {
		payload["characterId"] = subject
	}
	if s.world != nil {
		s.world.Broadcast("stats", []string{subject}, payload)
	}
	return updated, nil
}
