package voices

import (
	"math"
	"strings"
	"sync"
)

const (
	voiceHourMS  = 3_600_000.0
	voiceQuietMS = voiceHourMS
	voiceEasedMS = 4 * voiceHourMS
	voicePerDay  = 3
)

type MomentAnswers struct {
	Them   string // "ABOVE", "DISTANT", "JUNIOR", "CLOSE"
	News   string // "ONE_LINE", "NOTHING", "LIVELY", "STORY"
	Typing string // "FREE", "AWKWARD", "HARD"
	Around string // "HUSH", "SOME", "FINE"
}

type MomentWeights struct {
	Limit  float64
	Them   map[string]float64
	News   map[string]float64
	Still  map[string]float64
	Moving map[string]float64
	Around map[string]float64
}

// Spacing mirrors `spacing` in kazusa-ref `voices/moment.ts`: returns 0..1 multiplier.
func Spacing(nowMS int64, sentMS []int64, hasTrip bool, tripFromMS int64) float64 {
	if hasTrip {
		for _, at := range sentMS {
			if at <= nowMS && at >= tripFromMS {
				return 0
			}
		}
	}
	var todayCount int
	var latest int64 = -1
	dayAgo := nowMS - int64(24*voiceHourMS)
	for _, at := range sentMS {
		if at <= nowMS && at > dayAgo {
			todayCount++
			if at > latest {
				latest = at
			}
		}
	}
	if todayCount >= voicePerDay {
		return 0
	}
	if todayCount == 0 {
		return 1
	}
	since := float64(nowMS - latest)
	if since < voiceQuietMS {
		return 0
	}
	return math.Min(1.0, 0.5+(0.5*(since-voiceQuietMS))/(voiceEasedMS-voiceQuietMS))
}

// Score mirrors `score` in kazusa-ref `voices/moment.ts`.
func Score(w MomentWeights, a MomentAnswers, moving bool, spaced, habit float64) float64 {
	typingWeights := w.Still
	if moving {
		typingWeights = w.Moving
	}
	return w.Them[a.Them] * w.Around[a.Around] * ((w.News[a.News] + typingWeights[a.Typing]) / 2.0) * spaced * habit
}

// DefaultMomentWeights returns the default weights from `shared/skills/voice-judgment/SKILL.md`.
func DefaultMomentWeights() MomentWeights {
	return MomentWeights{
		Limit:  0.5,
		Them:   map[string]float64{"ABOVE": 0, "DISTANT": 0, "JUNIOR": 1, "CLOSE": 1},
		News:   map[string]float64{"ONE_LINE": 0, "NOTHING": 0, "LIVELY": 0.7, "STORY": 1},
		Still:  map[string]float64{"FREE": 0, "AWKWARD": 0.4, "HARD": 0.8},
		Moving: map[string]float64{"FREE": 0.8, "AWKWARD": 0.9, "HARD": 1},
		Around: map[string]float64{"HUSH": 0, "SOME": 0.7, "FINE": 1},
	}
}

// ValidMomentLevel checks whether `choice` belongs to the allowed rubric levels for `question`.
func ValidMomentLevel(question, choice string) bool {
	switch question {
	case "them":
		return choice == "ABOVE" || choice == "DISTANT" || choice == "JUNIOR" || choice == "CLOSE"
	case "news":
		return choice == "ONE_LINE" || choice == "NOTHING" || choice == "LIVELY" || choice == "STORY"
	case "typing":
		return choice == "FREE" || choice == "AWKWARD" || choice == "HARD"
	case "around":
		return choice == "HUSH" || choice == "SOME" || choice == "FINE"
	default:
		return false
	}
}

// VoiceOffer mirrors `VoiceOffer` in kazusa-ref `voices/moment.ts:267-270`.
type VoiceOffer struct {
	To string
}

type activeVoiceOffer struct {
	to    string
	chats map[string]bool
	used  bool
}

// MomentTracker holds per-turn voice offers (one voice message per offered turn, matching `voices/moment.ts`).
type MomentTracker struct {
	mu     sync.Mutex
	offers map[string]*activeVoiceOffer
}

func NewMomentTracker() *MomentTracker {
	return &MomentTracker{offers: make(map[string]*activeVoiceOffer)}
}

func normalizeChatAddress(sessionKey string) string {
	sk := strings.TrimSpace(sessionKey)
	if _, after, ok := strings.Cut(sk, ":chat:"); ok {
		return "chat:" + after
	}
	if strings.HasPrefix(sk, "chat:") {
		return sk
	}
	return "chat:" + sk
}

func (m *MomentTracker) SetOffer(agentID, to string, sessionKeys []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if to == "" || len(sessionKeys) == 0 {
		delete(m.offers, agentID)
		return
	}
	chats := make(map[string]bool, len(sessionKeys))
	for _, sk := range sessionKeys {
		chats[normalizeChatAddress(sk)] = true
	}
	m.offers[agentID] = &activeVoiceOffer{to: to, chats: chats}
}

func (m *MomentTracker) Offered(agentID string) *VoiceOffer {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.offers[agentID]
	if !ok || o == nil || o.used {
		return nil
	}
	return &VoiceOffer{To: o.to}
}

func (m *MomentTracker) Use(agentID, sessionKey string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.offers[agentID]
	if !ok || o == nil || o.used || !o.chats[normalizeChatAddress(sessionKey)] {
		return false
	}
	o.used = true
	return true
}

func (m *MomentTracker) Over(agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.offers, agentID)
}
