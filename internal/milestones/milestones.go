package milestones

import (
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type Manager struct {
	mu      sync.RWMutex
	store   *store.Store
	reached map[string]string
}

func NewManager(st *store.Store) *Manager {
	m := &Manager{
		store:   st,
		reached: make(map[string]string),
	}
	_ = st.GetWorldJSON("milestones", &m.reached)
	return m
}

// Reach records a world milestone once with an ISO timestamp.
func (m *Manager) Reach(name string) {
	m.mu.RLock()
	_, done := m.reached[name]
	m.mu.RUnlock()
	if done {
		return
	}
	m.mu.Lock()
	if _, done = m.reached[name]; !done {
		m.reached[name] = time.Now().UTC().Format(time.RFC3339)
		_ = m.store.SetWorldJSON("milestones", m.reached)
	}
	m.mu.Unlock()
}

func (m *Manager) Read() map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(m.reached))
	for k, v := range m.reached {
		out[k] = v
	}
	return out
}
