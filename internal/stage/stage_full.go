package stage

import (
	"fmt"
)

// Configure sets stage defaults (DefaultOnstage and starting Cast).
func (m *Manager) Configure(cfg StageConfig) {
	m.mu.Lock()
	m.cfg = cfg
	m.hasCfg = true
	m.mu.Unlock()
}

func (m *Manager) startsOnstage(id string) bool {
	m.mu.RLock()
	hasCfg, cfg := m.hasCfg, m.cfg
	m.mu.RUnlock()
	if !hasCfg {
		return true
	}
	if cfg.DefaultOnstage {
		return true
	}
	for _, c := range cfg.Cast {
		if c == id {
			return true
		}
	}
	return false
}

func (m *Manager) ensurePlayerIndex() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byPerson != nil {
		return m.byPerson
	}
	idx := make(map[string]string)
	for _, id := range m.store.ListAgentIDs("stage") {
		var rec StageRecord
		if m.store.GetAgentJSON(id, "stage", &rec) {
			m.cache[id] = rec
			if rec.PlayedBy != "" {
				idx[rec.PlayedBy] = id
			}
		}
	}
	m.byPerson = idx
	return idx
}

func (m *Manager) Lookup(id string) (StageRecord, bool) {
	m.mu.RLock()
	rec, ok := m.cache[id]
	m.mu.RUnlock()
	if ok {
		return rec, true
	}
	if m.store.GetAgentJSON(id, "stage", &rec) {
		m.mu.Lock()
		m.cache[id] = rec
		m.mu.Unlock()
		return rec, true
	}
	return StageRecord{}, false
}

func (m *Manager) IsOnstage(id string) bool {
	if rec, ok := m.Lookup(id); ok {
		return rec.Onstage
	}
	return m.startsOnstage(id)
}

func (m *Manager) IsSimulated(id string) bool {
	if rec, ok := m.Lookup(id); ok {
		return rec.Onstage && rec.PlayedBy == ""
	}
	return m.startsOnstage(id)
}

// PresentAt mirrors `presentAt` in `stage/stage.ts`.
func (m *Manager) PresentAt(id string, atMS int64) bool {
	rec, ok := m.Lookup(id)
	if !ok {
		return m.startsOnstage(id)
	}
	if rec.Onstage {
		return atMS >= rec.SinceMS
	}
	return atMS < rec.SinceMS
}

func (m *Manager) Onstage(ids []string) []string {
	out := make([]string, 0)
	for _, id := range ids {
		if m.IsOnstage(id) {
			out = append(out, id)
		}
	}
	return out
}

func (m *Manager) Simulated(ids []string) []string {
	out := make([]string, 0)
	for _, id := range ids {
		if m.IsSimulated(id) {
			out = append(out, id)
		}
	}
	return out
}

func (m *Manager) IsPlayed(id string) bool {
	rec, ok := m.Lookup(id)
	return ok && rec.PlayedBy != ""
}

func (m *Manager) Untouched() bool {
	return len(m.store.ListAgentIDs("stage")) == 0
}

func (m *Manager) Playing(personID string) (string, bool) {
	idx := m.ensurePlayerIndex()
	m.mu.RLock()
	id, ok := idx[personID]
	m.mu.RUnlock()
	return id, ok
}

func (m *Manager) PlayingNow(personID string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.byPerson == nil {
		return "", false
	}
	id, ok := m.byPerson[personID]
	return id, ok
}

func (m *Manager) Players() []Played {
	out := make([]Played, 0)
	for _, id := range m.store.ListAgentIDs("stage") {
		rec, ok := m.Lookup(id)
		if !ok || rec.PlayedBy == "" {
			continue
		}
		name := rec.PlayerName
		if name == "" {
			name = rec.PlayedBy
		}
		out = append(out, Played{
			Person:    Person{ID: rec.PlayedBy, Name: name},
			Character: id,
		})
	}
	return out
}

func (m *Manager) claim(id string, person Person, prev StageRecord, hasPrev bool) error {
	if hasPrev && prev.PlayedBy != "" && prev.PlayedBy != person.ID {
		return fmt.Errorf("%s is already being played.", id)
	}
	if cur, ok := m.Playing(person.ID); ok && cur != id {
		return fmt.Errorf("%s is playing someone else.", person.Name)
	}
	return nil
}

// Set records an onstage/offstage transition and optional simultaneous takeover (`set` in `stage.ts`).
func (m *Manager) Set(id string, onstage bool, atMS int64, person *Person) (StageRecord, bool, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	prev, hasPrev := m.Lookup(id)
	if !onstage && hasPrev && prev.PlayedBy != "" {
		return StageRecord{}, false, fmt.Errorf("%s is being played; stop playing them first.", id)
	}
	if person != nil {
		if !onstage {
			return StageRecord{}, false, fmt.Errorf("Only someone onstage can be played.")
		}
		if err := m.claim(id, *person, prev, hasPrev); err != nil {
			return StageRecord{}, false, err
		}
	}
	next := StageRecord{Onstage: onstage, SinceMS: atMS}
	if person != nil {
		next.PlayedBy = person.ID
		next.PlayerName = person.Name
		next.PlayedSince = atMS
		next.BroughtOn = true
	} else if hasPrev && prev.PlayedBy != "" {
		next.PlayedBy = prev.PlayedBy
		next.PlayerName = prev.PlayerName
		next.PlayedSince = prev.PlayedSince
		next.BroughtOn = prev.BroughtOn
		next.Activity = prev.Activity
		if next.PlayedSince == 0 {
			next.PlayedSince = atMS
		}
	}
	idx := m.ensurePlayerIndex()
	if err := m.store.SetAgentJSON(id, "stage", next); err != nil {
		return StageRecord{}, false, err
	}
	m.mu.Lock()
	m.cache[id] = next
	if person != nil {
		idx[person.ID] = id
	}
	m.mu.Unlock()
	return prev, hasPrev, nil
}

// SetPlayer assigns or clears who plays a character (`setPlayer` in `stage.ts`).
func (m *Manager) SetPlayer(id string, person *Person, atMS int64) (StageRecord, bool, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	idx := m.ensurePlayerIndex()
	prev, hasPrev := m.Lookup(id)
	if person != nil {
		if err := m.claim(id, *person, prev, hasPrev); err != nil {
			return StageRecord{}, false, err
		}
	}
	onstage := m.startsOnstage(id)
	since := atMS
	if hasPrev {
		onstage = prev.Onstage
		since = prev.SinceMS
	}
	if person != nil && !onstage {
		return StageRecord{}, false, fmt.Errorf("%s is offstage.", id)
	}
	next := StageRecord{Onstage: onstage, SinceMS: since}
	if person != nil {
		next.PlayedBy = person.ID
		next.PlayerName = person.Name
		next.PlayedSince = atMS
	}
	if err := m.store.SetAgentJSON(id, "stage", next); err != nil {
		return StageRecord{}, false, err
	}
	m.mu.Lock()
	m.cache[id] = next
	if hasPrev && prev.PlayedBy != "" {
		delete(idx, prev.PlayedBy)
	}
	if person != nil {
		idx[person.ID] = id
	}
	m.mu.Unlock()
	return prev, hasPrev, nil
}

// Forget removes a deleted character from in-memory stage caches so recreating the same ID starts fresh.
func (m *Manager) Forget(id string) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.cache[id]; ok && prev.PlayedBy != "" && m.byPerson != nil {
		delete(m.byPerson, prev.PlayedBy)
	}
	delete(m.cache, id)
}
