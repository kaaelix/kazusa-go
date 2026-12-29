package stage

import (
	"fmt"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type StageRecord struct {
	Onstage     bool   `json:"onstage"`
	SinceMS     int64  `json:"sinceMs"`
	PlayedBy    string `json:"playedBy,omitempty"`
	PlayerName  string `json:"playerName,omitempty"`
	PlayedSince int64  `json:"playedSince,omitempty"`
	BroughtOn   bool   `json:"broughtOn,omitempty"`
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
	return StageConfig{DefaultOnstage: true}
}

// Manager tracks onstage/offstage presence and player takeover ("play as character").
type Manager struct {
	mu       sync.RWMutex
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
	return StageRecord{Onstage: true}
}

func (m *Manager) SetOnstage(agentID string, onstage bool, simTimeMS int64) error {
	rec := m.Get(agentID)
	rec.Onstage = onstage
	rec.SinceMS = simTimeMS
	m.mu.Lock()
	m.cache[agentID] = rec
	m.mu.Unlock()
	return m.store.SetAgentJSON(agentID, "stage", rec)
}

func (m *Manager) PlayAs(agentID, playerID string, simTimeMS int64) error {
	return m.PlayAsPlayer(agentID, playerID, "", simTimeMS, false)
}

func (m *Manager) PlayAsPlayer(agentID, playerID, playerName string, simTimeMS int64, broughtOn bool) error {
	rec := m.Get(agentID)
	if rec.PlayedBy != "" && rec.PlayedBy != playerID {
		return fmt.Errorf("%s is already being played.", agentID)
	}
	rec.Onstage = true
	if rec.SinceMS == 0 {
		rec.SinceMS = simTimeMS
	}
	rec.PlayedBy = playerID
	rec.PlayerName = playerName
	rec.PlayedSince = simTimeMS
	if broughtOn {
		rec.BroughtOn = true
	}
	m.mu.Lock()
	m.cache[agentID] = rec
	m.mu.Unlock()
	return m.store.SetAgentJSON(agentID, "stage", rec)
}

func (m *Manager) ReleasePlayer(agentID string, simTimeMS int64) error {
	rec := m.Get(agentID)
	rec.PlayedBy = ""
	rec.PlayerName = ""
	rec.PlayedSince = 0
	rec.BroughtOn = false
	m.mu.Lock()
	m.cache[agentID] = rec
	m.mu.Unlock()
	return m.store.SetAgentJSON(agentID, "stage", rec)
}

func (m *Manager) IsAIControlled(agentID string) bool {
	rec := m.Get(agentID)
	return rec.Onstage && rec.PlayedBy == ""
}
