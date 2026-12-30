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

// Reach records a world milestone once with an ISO timestamp, merging persisted state first.
func (m *Manager) Reach(name string) {
	if name == "" || m == nil || m.store == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, done := m.reached[name]; done {
		return
	}
	var disk map[string]string
	if m.store.GetWorldJSON("milestones", &disk) {
		for k, v := range disk {
			if _, ok := m.reached[k]; !ok {
				m.reached[k] = v
			}
		}
	}
	if _, done := m.reached[name]; !done {
		m.reached[name] = time.Now().UTC().Format(time.RFC3339)
		_ = m.store.SetWorldJSON("milestones", m.reached)
	}
}

func (m *Manager) Read() map[string]string {
	if m == nil || m.store == nil {
		return map[string]string{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var disk map[string]string
	if m.store.GetWorldJSON("milestones", &disk) {
		for k, v := range disk {
			if _, ok := m.reached[k]; !ok {
				m.reached[k] = v
			}
		}
	}
	out := make(map[string]string, len(m.reached))
	for k, v := range m.reached {
		out[k] = v
	}
	return out
}
