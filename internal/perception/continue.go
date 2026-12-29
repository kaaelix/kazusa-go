package perception

import "sync"

type continuationEntry struct {
	note    string
	hasNote bool
	count   int
}

// Continuations mirrors `perception/continue.ts` for long-running system-agent (ARONA) jobs.
type Continuations struct {
	mu      sync.Mutex
	entries map[string]*continuationEntry
}

func NewContinuations() *Continuations {
	return &Continuations{entries: make(map[string]*continuationEntry)}
}

func (c *Continuations) Request(agentID, note string, limit int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[agentID]
	if !ok {
		e = &continuationEntry{}
		c.entries[agentID] = e
	}
	if e.hasNote {
		e.note = note
		return true
	}
	if e.count >= limit {
		return false
	}
	e.count++
	e.note = note
	e.hasNote = true
	return true
}

func (c *Continuations) Take(agentID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[agentID]
	if !ok || !e.hasNote {
		return "", false
	}
	note := e.note
	e.note = ""
	e.hasNote = false
	return note, true
}

func (c *Continuations) Reset(agentID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[agentID]; ok {
		e.count = 0
	}
}
