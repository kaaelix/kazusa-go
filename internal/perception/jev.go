package perception

import (
	"sync"
)

const maxTraces = 50

type PendingBurst struct {
	Sender    string
	Location  string
	Texts     []string
	FirstAtMS int64
	LastAtMS  int64
}

// CoalesceBurst groups rapid consecutive messages from the same sender into one stimulus.
func CoalesceBurst(existing *PendingBurst, sender, loc, text string, atMS int64) (*PendingBurst, bool) {
	if existing != nil && existing.Sender == sender && existing.Location == loc && (atMS-existing.LastAtMS) <= BurstWindowMS {
		existing.Texts = append(existing.Texts, text)
		existing.LastAtMS = atMS
		return existing, false
	}
	return &PendingBurst{
		Sender:    sender,
		Location:  loc,
		Texts:     []string{text},
		FirstAtMS: atMS,
		LastAtMS:  atMS,
	}, true
}

type BrainTrace struct {
	AgentID   string      `json:"agentId"`
	RunID     string      `json:"runId,omitempty"`
	SimTimeMS int64       `json:"simTimeMs"`
	Choice    string      `json:"choice"` // "RESPOND", "WAIT", "SILENT", "ERROR"
	Reason    string      `json:"reason"`
	Prompt    string      `json:"prompt,omitempty"`
	Thinking  string      `json:"thinking,omitempty"`
	ToolCalls []BrainStep `json:"toolCalls,omitempty"`
	Provider  string      `json:"provider,omitempty"`
	Model     string      `json:"model,omitempty"`
	InputTok  int         `json:"inputTok,omitempty"`
	OutputTok int         `json:"outputTok,omitempty"`
	ErrMsg    string      `json:"errMsg,omitempty"`
}

// TraceRing keeps only the latest N traces in memory so debugging stays <1 MB.
type TraceRing struct {
	mu     sync.Mutex
	traces []BrainTrace
}

func NewTraceRing() *TraceRing {
	return &TraceRing{}
}

func (r *TraceRing) Add(t BrainTrace) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.traces = append(r.traces, t)
	if len(r.traces) > maxTraces {
		r.traces = r.traces[len(r.traces)-maxTraces:]
	}
}

func (r *TraceRing) List() []BrainTrace {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]BrainTrace, len(r.traces))
	copy(out, r.traces)
	return out
}
