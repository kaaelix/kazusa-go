package perception

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

const (
	BurstWindowMS            = int64(60_000)
	HoldSettleMS             = int64(5_000)
	OnScreenCoalesceMS       = int64(2_500)
	OnScreenTypingCoalesceMS = int64(5_000)
	FirstSilenceMS           = int64(3 * 60_000)
	ExcerptChars             = 100

	OutageAfter       = 3
	OutageFirstWaitMS = int64(60_000)
	OutageMaxWaitMS   = int64(15 * 60_000)
)

// StimulusKeySHA256 matches `stimulusKey` in kazusa-ref `stimulus.ts` (without HTML escaping `<`, `>`, `&`).
func StimulusKeySHA256(sessionKey, id string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]string{sessionKey, id})
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	return hex.EncodeToString(sum[:])
}

type PendingUntil struct {
	TaskID    string `json:"taskId,omitempty"`
	NotBefore int64  `json:"notBefore,omitempty"`
}

type SilenceMeta struct {
	MessageID string `json:"messageId"`
	Looks     int    `json:"looks"`
	Since     int64  `json:"since"`
}

type DeadlineMeta struct {
	TaskID string `json:"taskId"`
	EndAt  string `json:"endAt"`
}

type PendingItem struct {
	ID             string        `json:"id"`
	SessionKey     string        `json:"sessionKey"`
	Sender         string        `json:"sender"`
	SenderName     string        `json:"senderName,omitempty"`
	Text           string        `json:"text"`
	Timestamp      int64         `json:"timestamp"`
	Deadline       *DeadlineMeta `json:"deadline,omitempty"`
	Idle           bool          `json:"idle,omitempty"`
	Resume         bool          `json:"resume,omitempty"`
	Foreseen       bool          `json:"foreseen,omitempty"`
	Silence        *SilenceMeta  `json:"silence,omitempty"`
	ByPlayer       bool          `json:"byPlayer,omitempty"`
	OneToOne       bool          `json:"oneToOne,omitempty"`
	Prompt         bool          `json:"prompt,omitempty"`
	Paced          bool          `json:"paced,omitempty"`
	Action         string        `json:"action,omitempty"` // "QUEUE_NEXT" | "STEER"
	AtPause        bool          `json:"atPause,omitempty"`
	ReviewAfterRun bool          `json:"reviewAfterRun,omitempty"`
	Until          *PendingUntil `json:"until,omitempty"`
	BurstKeys      []string      `json:"burstKeys,omitempty"`
	BurstAt        int64         `json:"burstAt,omitempty"`
	HeldAt         int64         `json:"heldAt,omitempty"`
}

func (p PendingItem) Keys() []string {
	out := make([]string, 0, 1+len(p.BurstKeys))
	out = append(out, StimulusKeySHA256(p.SessionKey, p.ID))
	out = append(out, p.BurstKeys...)
	return out
}

func (p PendingItem) IsHuddle() bool {
	return strings.Contains(p.SessionKey, ":chat:huddle:")
}

func (p PendingItem) IsChatLine() bool {
	return p.Deadline == nil && !p.Idle && p.Silence == nil && strings.Contains(p.SessionKey, ":chat:")
}

func (p PendingItem) IsPrivate() bool {
	return p.Deadline == nil && !p.Idle && strings.Contains(p.SessionKey, ":chat:direct:")
}

// IsScored mirrors `isScored` in kazusa-ref `perception/perception.ts`.
func (p PendingItem) IsScored() bool {
	return p.IsPrivate() || (p.IsChatLine() && strings.Contains(p.SessionKey, ":chat:group:"))
}

func (p PendingItem) WorthShowing() bool {
	return p.IsChatLine() && (!p.IsHuddle() || p.ByPlayer)
}

func ExcerptOf(text string) string {
	s := strings.Join(strings.Fields(text), " ")
	r := []rune(s)
	if len(r) <= ExcerptChars {
		return s
	}
	return strings.TrimRight(string(r[:ExcerptChars-1]), " \t\n\r") + "…"
}

type BrainOutage struct {
	Failures int   `json:"failures"`
	Until    int64 `json:"until"`
}

func NoBrainOutage() BrainOutage {
	return BrainOutage{Failures: 0, Until: 0}
}

func (o BrainOutage) RecordFailure(nowMS int64) BrainOutage {
	f := o.Failures + 1
	if f < OutageAfter {
		return BrainOutage{Failures: f, Until: 0}
	}
	shift := f - OutageAfter
	if shift > 10 {
		shift = 10
	}
	wait := OutageFirstWaitMS << uint(shift)
	if wait > OutageMaxWaitMS {
		wait = OutageMaxWaitMS
	}
	return BrainOutage{Failures: f, Until: nowMS + wait}
}

type BrainFailure struct {
	RunID    string `json:"runId"`
	Error    string `json:"error"`
	At       int64  `json:"at"`
	Reason   string `json:"reason,omitempty"`
	Provider string `json:"provider,omitempty"`
}

type LetGo struct {
	At    int64 `json:"at,omitempty"`
	Until int64 `json:"until"`
	Holds int   `json:"holds"`
}

type TunedOutEntry struct {
	Conversation string `json:"conversation"`
	At           int64  `json:"at"`
}

type Delivery struct {
	ID          string   `json:"id"`
	AgentID     string   `json:"agentId"`
	Mode        string   `json:"mode"` // "followup" | "steer"
	Message     string   `json:"message"`
	IDs         []string `json:"ids,omitempty"`
	Keys        []string `json:"keys"`
	SessionKeys []string `json:"sessionKeys"`
	Guidance    []string `json:"guidance,omitempty"`
	Shown       bool     `json:"shown,omitempty"`
	AtPause     bool     `json:"atPause,omitempty"`
	CreatedAt   int64    `json:"createdAt"`
}

// PerceptionState is the durable per-character state persisted in SQLite (`agent_state`).
type PerceptionState struct {
	Pending       []PendingItem    `json:"pending"`
	Active        *Delivery        `json:"active,omitempty"`
	Deliveries    []Delivery       `json:"deliveries,omitempty"`
	Carried       []Delivery       `json:"carried,omitempty"`
	Steers        []Delivery       `json:"steers,omitempty"`
	Quarantined   []Delivery       `json:"quarantined,omitempty"`
	ReadKeys      []string         `json:"readKeys,omitempty"`
	TunedOut      []TunedOutEntry  `json:"tunedOut,omitempty"`
	Owed          map[string]int64 `json:"owed,omitempty"`
	LetGo         map[string]LetGo `json:"letGo,omitempty"`
	Guidance      []string         `json:"guidance,omitempty"`
	BrainKeys     []string         `json:"brainKeys,omitempty"`
	BrainChats    []string         `json:"brainChats,omitempty"`
	BrainContext  string           `json:"brainContext,omitempty"`
	Stopped       bool             `json:"stopped,omitempty"`
	CheckedIn     string           `json:"checkedIn,omitempty"`
	PlayerAt      int64            `json:"playerAt,omitempty"`
	TurnAt        int64            `json:"turnAt,omitempty"`
	Outage        BrainOutage      `json:"outage"`
	LastFailure   *BrainFailure    `json:"lastFailure,omitempty"`
	CurrentRunID  string           `json:"currentRunId,omitempty"`
	CurrentTurnAt int64            `json:"currentTurnAt,omitempty"`
	SpeechCount   int              `json:"speechCount,omitempty"`
}

func LoadPerceptionState(st *store.Store, agentID string) PerceptionState {
	var ps PerceptionState
	if !st.GetAgentJSON(agentID, "perception", &ps) {
		ps = PerceptionState{
			Pending: []PendingItem{},
			LetGo:   make(map[string]LetGo),
		}
	}
	if ps.LetGo == nil {
		ps.LetGo = make(map[string]LetGo)
	}
	return ps
}

func SavePerceptionState(st *store.Store, agentID string, ps PerceptionState) error {
	if len(ps.ReadKeys) > 512 {
		ps.ReadKeys = ps.ReadKeys[len(ps.ReadKeys)-512:]
	}
	return st.SetAgentJSON(agentID, "perception", ps)
}

// InCustody returns keys currently in-flight (matching `inCustody` in kazusa-ref `perception/perception.ts:374-380`).
// Does NOT include historical ReadKeys so cleared/read items never block pruning or clearing.
func InCustody(ps PerceptionState) map[string]bool {
	set := make(map[string]bool)
	if ps.Active != nil {
		for _, k := range ps.Active.Keys {
			set[k] = true
		}
	}
	for _, s := range ps.Steers {
		for _, k := range s.Keys {
			set[k] = true
		}
	}
	for _, d := range ps.Deliveries {
		for _, k := range d.Keys {
			set[k] = true
		}
	}
	for _, c := range ps.Carried {
		for _, k := range c.Keys {
			set[k] = true
		}
	}
	return set
}
