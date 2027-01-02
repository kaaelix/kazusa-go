package stage

import (
	"fmt"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// PlayedActivity mirrors `PlayedActivity` in kazusa-ref `stage/stage.ts` (#283).
type PlayedActivity struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	StartedAt   int64  `json:"startedAt"`
}

type StageRecord struct {
	Onstage     bool            `json:"onstage"`
	SinceMS     int64           `json:"sinceMs"`
	PlayedBy    string          `json:"playedBy,omitempty"`
	PlayerName  string          `json:"playerName,omitempty"`
	PlayedSince int64           `json:"playedSince,omitempty"`
	BroughtOn   bool            `json:"broughtOn,omitempty"`
	Activity    *PlayedActivity `json:"activity,omitempty"`
}

// Person identifies a human player taking over a character.
type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Played pairs a person with the character they currently play.
type Played struct {
	Person    Person `json:"person"`
	Character string `json:"character"`
}

// StageConfig mirrors `STAGE_CONFIG` in kazusa-ref `stage/stage.ts`.
type StageConfig struct {
	DefaultOnstage bool     `json:"defaultOnstage"`
	Cast           []string `json:"cast"`
}

func DefaultStageConfig() StageConfig {
	return StageConfig{DefaultOnstage: true, Cast: []string{}}
}

// Manager tracks onstage/offstage presence and player takeover ("play as character").
type Manager struct {
	mu       sync.RWMutex
	writeMu  sync.Mutex
	store    *store.Store
	cache    map[string]StageRecord
	byPerson map[string]string
	cfg      StageConfig
	hasCfg   bool
}

func NewManager(st *store.Store) *Manager {
	return &Manager{
		store: st,
		cache: make(map[string]StageRecord),
	}
}

func (m *Manager) Get(agentID string) StageRecord {
	m.mu.RLock()
	rec, ok := m.cache[agentID]
	m.mu.RUnlock()
	if ok {
		return rec
	}
	if m.store.GetAgentJSON(agentID, "stage", &rec) {
		m.mu.Lock()
		m.cache[agentID] = rec
		m.mu.Unlock()
		return rec
	}
	m.mu.RLock()
	hasCfg, cfg := m.hasCfg, m.cfg
	m.mu.RUnlock()
	defOn := true
	if hasCfg {
		defOn = cfg.DefaultOnstage
		if !defOn {
			for _, id := range cfg.Cast {
				if id == agentID {
					defOn = true
					break
				}
			}
		}
	}
	return StageRecord{Onstage: defOn}
}

func (m *Manager) SetOnstage(agentID string, onstage bool, simTimeMS int64) error {
	_, _, err := m.Set(agentID, onstage, simTimeMS, nil)
	return err
}

func (m *Manager) PlayAs(agentID, playerID string, simTimeMS int64) error {
	return m.PlayAsPlayer(agentID, playerID, "", simTimeMS, false)
}

func (m *Manager) PlayAsPlayer(agentID, playerID, playerName string, simTimeMS int64, broughtOn bool) error {
	name := playerName
	if name == "" {
		name = playerID
	}
	p := &Person{ID: playerID, Name: name}
	if broughtOn {
		_, _, err := m.Set(agentID, true, simTimeMS, p)
		return err
	}
	_, _, err := m.SetPlayer(agentID, p, simTimeMS)
	return err
}

func (m *Manager) ReleasePlayer(agentID string, simTimeMS int64) error {
	_, _, err := m.SetPlayer(agentID, nil, simTimeMS)
	return err
}

// SetActivity sets or clears a played character's current activity (`stage/stage.ts` #283).
// Returns the previous StageRecord.
func (m *Manager) SetActivity(agentID string, activity *PlayedActivity) (StageRecord, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	prev := m.Get(agentID)
	if activity == nil && prev.Activity == nil {
		return prev, nil
	}
	if prev.PlayedBy == "" {
		return prev, fmt.Errorf("%s isn't being played.", agentID)
	}
	next := prev
	if activity != nil {
		cp := *activity
		next.Activity = &cp
	} else {
		next.Activity = nil
	}
	if err := m.store.SetAgentJSON(agentID, "stage", next); err != nil {
		return prev, err
	}
	m.mu.Lock()
	m.cache[agentID] = next
	m.mu.Unlock()
	return prev, nil
}

func (m *Manager) IsAIControlled(agentID string) bool {
	rec := m.Get(agentID)
	return rec.Onstage && rec.PlayedBy == ""
}
