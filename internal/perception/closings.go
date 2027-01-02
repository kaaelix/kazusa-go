package perception

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

const (
	closingsKept     = 40
	closingsMaxChars = 2000
)

// Closing mirrors `Closing` in kazusa-ref `perception/closings.ts`.
type Closing struct {
	RunID string    `json:"runId"`
	Call  BrainCall `json:"call"`
}

// ClosingCall extracts the tool-free closing call at the end of a run's transcript rows
// (`closingCall` in kazusa-ref `perception/closings.ts:22-48`).
func ClosingCall(runID string, rows []TranscriptRow) *BrainCall {
	if runID == "" || len(rows) == 0 {
		return nil
	}
	start := 0
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Role == "user" {
			start = i + 1
			break
		}
	}
	run := rows[start:]
	var last *TranscriptRow
	acted := false
	for i := range run {
		if run[i].Role == "toolResult" {
			acted = true
		}
		if run[i].Role == "assistant" {
			last = &run[i]
		}
	}
	if last == nil {
		return nil
	}
	steps := traceStepsOf(last.Content)
	for _, st := range steps {
		if st.Type == "tool" {
			return nil
		}
	}
	if last.ErrMsg != "" {
		return nil
	}
	closing := taskman.ClosingOf(traceTextOf(last.Content))
	if acted && closing != "note" && closing != "typed" {
		return nil
	}
	clipped := make([]BrainStep, len(steps))
	for i, st := range steps {
		if st.Type == "text" && (closing == "note" || closing == "typed") {
			st.Text = taskman.WithoutSilent(st.Text)
		}
		if st.Type != "tool" {
			r := []rune(st.Text)
			if len(r) > closingsMaxChars {
				st.Text = string(r[:closingsMaxChars]) + "…"
			}
		}
		clipped[i] = st
	}
	return &BrainCall{
		ID:         "closing:" + runID,
		At:         last.TS,
		Provider:   last.Prov,
		Model:      last.Model,
		StopReason: last.Stop,
		Usage:      last.Usage,
		Steps:      clipped,
		Closing:    closing,
	}
}

// BrainClosingsStore persists each character's latest closing calls (`brain-closings` namespace).
type BrainClosingsStore struct {
	mu    sync.RWMutex
	st    *store.Store
	cache map[string][]Closing
}

func NewBrainClosingsStore(st *store.Store) *BrainClosingsStore {
	return &BrainClosingsStore{
		st:    st,
		cache: make(map[string][]Closing),
	}
}

func (b *BrainClosingsStore) Lookup(agentID string) []Closing {
	if b == nil || agentID == "" {
		return nil
	}
	b.mu.RLock()
	if cached, ok := b.cache[agentID]; ok {
		out := append([]Closing(nil), cached...)
		b.mu.RUnlock()
		return out
	}
	b.mu.RUnlock()
	if b.st == nil {
		return nil
	}
	var loaded []Closing
	if !b.st.GetAgentJSON(agentID, "brain-closings", &loaded) {
		loaded = nil
	}
	b.mu.Lock()
	b.cache[agentID] = append([]Closing(nil), loaded...)
	b.mu.Unlock()
	return loaded
}

func (b *BrainClosingsStore) Record(agentID, runID string, call *BrainCall) {
	if b == nil || agentID == "" || runID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	kept, ok := b.cache[agentID]
	if !ok && b.st != nil {
		var loaded []Closing
		if b.st.GetAgentJSON(agentID, "brain-closings", &loaded) {
			kept = loaded
		}
	}
	others := make([]Closing, 0, len(kept)+1)
	for _, c := range kept {
		if c.RunID != runID {
			others = append(others, c)
		}
	}
	if call == nil && len(others) == len(kept) {
		return
	}
	if call != nil {
		others = append(others, Closing{RunID: runID, Call: *call})
	}
	if len(others) > closingsKept {
		others = others[len(others)-closingsKept:]
	}
	// Round-trip through JSON to strip nil/empty transient fields cleanly.
	raw, err := json.Marshal(others)
	if err == nil {
		var clean []Closing
		if json.Unmarshal(raw, &clean) == nil {
			others = clean
		}
	}
	b.cache[agentID] = append([]Closing(nil), others...)
	if b.st != nil {
		_ = b.st.SetAgentJSON(agentID, "brain-closings", others)
	}
}

func (b *BrainClosingsStore) Forget(agentID string) {
	if b == nil || agentID == "" {
		return
	}
	b.mu.Lock()
	delete(b.cache, agentID)
	b.mu.Unlock()
	if b.st != nil {
		_ = b.st.DeleteAgentState(agentID, "brain-closings")
	}
}

// sanitizeClosingRunID normalizes run IDs with optional compaction suffix.
func sanitizeClosingRunID(runID string) string {
	id, _, _ := strings.Cut(strings.TrimSpace(runID), ":compaction:")
	return id
}
