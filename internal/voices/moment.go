package voices

import (
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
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

// VoiceJudgmentRubric mirrors `RUBRIC` frontmatter in `shared/skills/voice-judgment/SKILL.md`
// and `voices/moment.ts:110-189`.
type VoiceJudgmentRubric struct {
	Version      string
	Instructions string
	Questions    map[string]VoiceJudgmentQuestion
	Weights      MomentWeights
}

type VoiceJudgmentQuestion struct {
	Description string            `yaml:"description"`
	Criteria    map[string]string `yaml:"criteria"`
}

type voiceJudgmentFrontmatter struct {
	Metadata struct {
		RubricVersion string `yaml:"rubricVersion"`
	} `yaml:"metadata"`
	Weights struct {
		Limit  float64            `yaml:"limit"`
		Them   map[string]float64 `yaml:"them"`
		News   map[string]float64 `yaml:"news"`
		Still  map[string]float64 `yaml:"still"`
		Moving map[string]float64 `yaml:"moving"`
		Around map[string]float64 `yaml:"around"`
	} `yaml:"weights"`
	Rubric struct {
		Instructions string                           `yaml:"instructions"`
		Questions    map[string]VoiceJudgmentQuestion `yaml:"questions"`
	} `yaml:"rubric"`
}

// ParseVoiceJudgmentRubric parses `voice-judgment/SKILL.md` frontmatter (`voices/moment.ts:110-189`).
func ParseVoiceJudgmentRubric(raw string) (*VoiceJudgmentRubric, error) {
	fm, _, err := markdown.ReadFrontmatter[voiceJudgmentFrontmatter](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(fm.Rubric.Instructions) == "" || len(fm.Rubric.Questions) == 0 {
		return nil, fmt.Errorf("voice-judgment rubric missing instructions or questions")
	}
	w := DefaultMomentWeights()
	if fm.Weights.Limit > 0 {
		w.Limit = fm.Weights.Limit
	}
	if len(fm.Weights.Them) > 0 {
		w.Them = fm.Weights.Them
	}
	if len(fm.Weights.News) > 0 {
		w.News = fm.Weights.News
	}
	if len(fm.Weights.Still) > 0 {
		w.Still = fm.Weights.Still
	}
	if len(fm.Weights.Moving) > 0 {
		w.Moving = fm.Weights.Moving
	}
	if len(fm.Weights.Around) > 0 {
		w.Around = fm.Weights.Around
	}
	ver := strings.TrimSpace(fm.Metadata.RubricVersion)
	if ver == "" {
		ver = "7"
	}
	return &VoiceJudgmentRubric{
		Version:      ver,
		Instructions: strings.TrimSpace(fm.Rubric.Instructions),
		Questions:    fm.Rubric.Questions,
		Weights:      w,
	}, nil
}

// BuildQuestions builds the Jev choice questions batch (`questionsOf` in `voices/moment.ts:158-189`).
func (r *VoiceJudgmentRubric) BuildQuestions(peopleKeys []string) (map[string]any, error) {
	if r == nil {
		return nil, fmt.Errorf("nil voice-judgment rubric")
	}
	levelOrder := map[string][]string{
		"them":   {"ABOVE", "DISTANT", "JUNIOR", "CLOSE"},
		"news":   {"ONE_LINE", "NOTHING", "LIVELY", "STORY"},
		"typing": {"FREE", "AWKWARD", "HARD"},
		"around": {"HUSH", "SOME", "FINE"},
	}
	out := make(map[string]any, 3+len(peopleKeys))
	addQ := func(id, of, person string) error {
		q, ok := r.Questions[of]
		if !ok {
			return fmt.Errorf("voice-judgment lacks question %s", of)
		}
		crit := make(map[string]string, len(levelOrder[of]))
		for _, lv := range levelOrder[of] {
			words := strings.TrimSpace(q.Criteria[lv])
			if words == "" {
				return fmt.Errorf("voice-judgment lacks %s.%s", of, lv)
			}
			crit[lv] = words
		}
		desc := strings.ReplaceAll(strings.TrimSpace(q.Description), "{person}", person)
		out[id] = map[string]any{
			"type":         "choice",
			"instructions": r.Instructions + "\n\n" + desc,
			"criteria":     crit,
		}
		return nil
	}
	for _, pk := range peopleKeys {
		if err := addQ("them_"+pk, "them", pk); err != nil {
			return nil, err
		}
	}
	for _, of := range []string{"news", "typing", "around"} {
		if err := addQ(of, of, ""); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// LanguageDisplayName mirrors `Intl.DisplayNames("en", {type:"language"})` in `voices/register.ts:794`.
func LanguageDisplayName(code string) string {
	c := strings.TrimSpace(code)
	if c == "" {
		return ""
	}
	base := strings.ToLower(c)
	if idx := strings.IndexAny(base, "-_"); idx > 0 {
		base = base[:idx]
	}
	names := map[string]string{
		"en": "English",
		"ja": "Japanese",
		"ko": "Korean",
		"zh": "Chinese",
		"id": "Indonesian",
		"ms": "Malay",
		"es": "Spanish",
		"fr": "French",
		"de": "German",
		"it": "Italian",
		"pt": "Portuguese",
		"ru": "Russian",
		"th": "Thai",
		"vi": "Vietnamese",
		"tl": "Tagalog",
		"ar": "Arabic",
		"hi": "Hindi",
		"tr": "Turkish",
		"nl": "Dutch",
		"pl": "Polish",
		"uk": "Ukrainian",
	}
	if name, ok := names[base]; ok {
		return name
	}
	return c
}
