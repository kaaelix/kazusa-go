package perception

import (
	"math"
	"math/rand"
)

// Stimulus mirrors `STIMULUS` from kazusa-ref `stimulus.ts`.
type Stimulus struct {
	SessionKey   string `json:"sessionKey"`
	Sender       string `json:"sender,omitempty"`
	SenderName   string `json:"senderName,omitempty"`
	MessageID    string `json:"messageId,omitempty"`
	Text         string `json:"text,omitempty"`
	Timestamp    int64  `json:"timestamp"`
	ByPlayer     bool   `json:"byPlayer,omitempty"`
	Outsider     bool   `json:"outsider,omitempty"`
	OneToOne     bool   `json:"oneToOne,omitempty"`
	Opening      bool   `json:"opening,omitempty"`
	Foreseen     bool   `json:"foreseen,omitempty"`
	Idle         bool   `json:"idle,omitempty"`
	Deadline     bool   `json:"deadline,omitempty"`
	Silence      bool   `json:"silence,omitempty"`
	Console      bool   `json:"console,omitempty"`
	Urgent       bool   `json:"urgent,omitempty"`
	WakeOnTaskID string `json:"wakeOnTaskId,omitempty"`
}

// StimulusKey returns the deterministic deduplication key for a stimulus.
func StimulusKey(s Stimulus) string {
	if s.MessageID != "" {
		return s.SessionKey + ":" + s.MessageID
	}
	kind := "evt"
	switch {
	case s.Deadline:
		kind = "deadline"
	case s.Idle:
		kind = "idle"
	case s.Silence:
		kind = "silence"
	}
	return s.SessionKey + ":" + kind + ":" + itoa64(s.Timestamp)
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

type SystemAgentLimits struct {
	MaxModelCalls      int `json:"maxModelCalls"`
	MaxToolCalls       int `json:"maxToolCalls"`
	MaxThinkingSeconds int `json:"maxThinkingSeconds"`
	MaxContinuations   int `json:"maxContinuations"`
}

// Config mirrors `PERCEPTION_CONFIG` in kazusa-ref `perception/types.ts`.
type Config struct {
	MaxModelCalls       int               `json:"maxModelCalls"`
	MaxToolCalls        int               `json:"maxToolCalls"`
	MaxThinkingSeconds  int               `json:"maxThinkingSeconds"`
	SystemAgent         SystemAgentLimits `json:"systemAgent"`
	MaxConcurrentBrains int               `json:"maxConcurrentBrains"`
	AnswerPlayersFirst  bool              `json:"answerPlayersFirst"`
	CoalesceWindowMS    int64             `json:"coalesceWindowMs"`
	MidTurnGatherMS     int64             `json:"midTurnGatherMs"`
	MaxBatchSize        int               `json:"maxBatchSize"`
	MaxBatchChars       int               `json:"maxBatchChars"`
	DecisionTimeoutMS   int64             `json:"decisionTimeoutMs"`
	StaleChatterMS      int64             `json:"staleChatterMs"`
	ReadinessPollMS     int64             `json:"readinessPollMs"`
	HandoffRetryMS      int64             `json:"handoffRetryMs"`
}

func DefaultConfig() Config {
	return Config{
		MaxModelCalls:      6,
		MaxToolCalls:       12,
		MaxThinkingSeconds: 180,
		SystemAgent: SystemAgentLimits{
			MaxModelCalls:      500,
			MaxToolCalls:       1000,
			MaxThinkingSeconds: 7200,
			MaxContinuations:   40,
		},
		MaxConcurrentBrains: 16,
		AnswerPlayersFirst:  true,
		CoalesceWindowMS:    10_000,
		MidTurnGatherMS:     10_000,
		MaxBatchSize:        16,
		MaxBatchChars:       48_000,
		DecisionTimeoutMS:   30_000,
		StaleChatterMS:      120_000,
		ReadinessPollMS:     30_000,
		HandoffRetryMS:      30_000,
	}
}

type AttentionAction string

const (
	AttentionSteer     AttentionAction = "STEER"
	AttentionQueueNext AttentionAction = "QUEUE_NEXT"
	AttentionDefer     AttentionAction = "DEFER"
	AttentionIgnore    AttentionAction = "IGNORE"
)

type AttentionDecision struct {
	Action  AttentionAction `json:"action"`
	DelayMS int64           `json:"delayMs"`
}

type CloseSpec struct {
	MS    int64 `json:"ms"`
	Holds int   `json:"holds"`
}

type DecisionTrace struct {
	Source       string     `json:"source"` // "model" | "automatic" | "fallback"
	Choice       string     `json:"choice,omitempty"`
	LatencyScore *float64   `json:"latencyScore,omitempty"`
	Rests        bool       `json:"rests,omitempty"`
	Closes       *CloseSpec `json:"closes,omitempty"`
	Owed         bool       `json:"owed,omitempty"`
	LookAt       *int64     `json:"lookAt,omitempty"`
	Note         string     `json:"note,omitempty"`
	TunedOut     string     `json:"tunedOut,omitempty"`
}

type PassedLine struct {
	MessageID string `json:"messageId"`
	ChatID    string `json:"chatId"`
	Sender    string `json:"sender"`
	Excerpt   string `json:"excerpt"`
	Count     int    `json:"count,omitempty"`
}

type DecisionActivity struct {
	Type        string `json:"type"`
	Description string `json:"description"`
	EndAt       int64  `json:"endAt"`
}

type DecisionRecord struct {
	SimTime  int64             `json:"simTime"`
	WallTime int64             `json:"wallTime"`
	Outcome  string            `json:"outcome,omitempty"` // "ignored" | "deferred"
	Lines    []PassedLine      `json:"lines"`
	TunedOut string            `json:"tunedOut,omitempty"`
	Activity *DecisionActivity `json:"activity,omitempty"`
}

type CurrentSpeech struct {
	SessionKey string   `json:"sessionKey,omitempty"`
	Medium     string   `json:"medium,omitempty"` // "typing" | "speaking"
	State      string   `json:"state,omitempty"`  // "composing" | "waiting_for_floor"
	Said       []string `json:"said"`
	Unsaid     []string `json:"unsaid"`
}

type SpeechHandoff struct {
	Message string `json:"message"`
	AtPause bool   `json:"atPause,omitempty"`
}

type SpeechSource interface {
	Current(agentID string) *CurrentSpeech
	Interrupt(agentID string, handoff *SpeechHandoff) bool
	PeerTyping(agentID, sessionKey string) bool
}

type ConversationSource interface {
	TuneOut(agentID, conversation string) bool
}

// LatencyMS maps a `response_latency` score onto rubric anchors in log(1 + minutes) space with ±20% jitter.
func LatencyMS(score float64, anchors []float64, randomFn func() float64) int64 {
	if len(anchors) == 0 || math.IsNaN(score) || math.IsInf(score, 0) {
		return 0
	}
	if randomFn == nil {
		randomFn = rand.Float64
	}
	pos := math.Min(math.Max(score, 0), float64(len(anchors)-1))
	lower := int(math.Floor(pos))
	upper := int(math.Ceil(pos))
	from := math.Log1p(anchors[lower])
	to := math.Log1p(anchors[upper])
	minutes := math.Expm1(from + (to-from)*(pos-float64(lower)))
	return int64(math.Round(minutes * 60_000.0 * (0.8 + 0.4*randomFn())))
}
