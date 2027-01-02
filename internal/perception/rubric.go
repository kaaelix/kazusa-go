package perception

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// RubricQuestion mirrors one choice question from `shared/skills/perception/SKILL.md`.
type RubricQuestion struct {
	Description string            `yaml:"description"`
	Criteria    map[string]string `yaml:"criteria"`
}

// LatencyAnchor mirrors one anchor in `rubric.questions.response_latency`.
type LatencyAnchor struct {
	Minutes     float64 `yaml:"minutes"`
	Description string  `yaml:"description"`
}

// ReplyWeightsOverride uses pointer fields so explicit 0 YAML values override defaults.
type ReplyWeightsOverride struct {
	Talk          *float64 `yaml:"talk"`
	Ask           *float64 `yaml:"ask"`
	Stuck         *float64 `yaml:"stuck"`
	None          *float64 `yaml:"none"`
	Some          *float64 `yaml:"some"`
	Friend        *float64 `yaml:"friend"`
	Compels       *float64 `yaml:"compels"`
	Spark         *float64 `yaml:"spark"`
	Slow          *float64 `yaml:"slow"`
	Floods        *float64 `yaml:"floods"`
	No            *float64 `yaml:"no"`
	Peek          *float64 `yaml:"peek"`
	FloodsPeek    *float64 `yaml:"floodsPeek"`
	TiresFrom     *float64 `yaml:"tiresFrom"`
	PerText       *float64 `yaml:"perText"`
	FloodsPerText *float64 `yaml:"floodsPerText"`
	TiresMost     *float64 `yaml:"tiresMost"`
	PerChat       *float64 `yaml:"perChat"`
	ChatsMost     *float64 `yaml:"chatsMost"`
	Ease          *float64 `yaml:"ease"`
	Bar           *float64 `yaml:"bar"`
	GroupFrom     *float64 `yaml:"groupFrom"`
	PerLine       *float64 `yaml:"perLine"`
	PerOwn        *float64 `yaml:"perOwn"`
	OutsiderOwn   *float64 `yaml:"outsiderOwn"`
	Closed        *float64 `yaml:"closed"`
	Holds         *int     `yaml:"holds"`
}

// AgainConfigOverride uses pointer fields so explicit 0 YAML values override defaults.
type AgainConfigOverride struct {
	Minutes []float64 `yaml:"minutes"`
	Ask     *float64  `yaml:"ask"`
	Talk    *float64  `yaml:"talk"`
	Slow    *float64  `yaml:"slow"`
	Compels *float64  `yaml:"compels"`
	None    *float64  `yaml:"none"`
}

var reSkillFrontmatter = regexp.MustCompile(`(?s)\A---\r?\n(.*?)\r?\n---(?:\r?\n|\z)`)

func unmarshalSkillFrontmatterStrict[T any](raw string) (T, error) {
	var data T
	m := reSkillFrontmatter.FindStringSubmatch(raw)
	if m == nil {
		return data, fmt.Errorf("perception skill missing frontmatter")
	}
	if err := yaml.Unmarshal([]byte(m[1]), &data); err != nil {
		return data, fmt.Errorf("perception skill invalid yaml: %w", err)
	}
	return data, nil
}

type PerceptionRubric struct {
	Version        string
	Instructions   string
	ReplyQuestions map[string]RubricQuestion
	GroupQuestions map[string]RubricQuestion
	Questions          map[string]RubricQuestion
	LatencyDescription string
	LatencyAnchors     []LatencyAnchor
	Habit          Habit
	Habits         map[string]Habit
	Weights        ReplyWeights
	Again          AgainConfig
}

// ForAgent returns a rubric view with any per-agent habit override applied without duplicating the shared rubric maps.
func (pr *PerceptionRubric) ForAgent(agentID string) *PerceptionRubric {
	if pr == nil || agentID == "" || len(pr.Habits) == 0 {
		return pr
	}
	h, ok := pr.Habits[agentID]
	if !ok || h == pr.Habit {
		return pr
	}
	cp := *pr
	cp.Habit = h
	return &cp
}

type perceptionSkillFrontmatter struct {
	Metadata struct {
		RubricVersion string `yaml:"rubricVersion"`
	} `yaml:"metadata"`
	Rubric struct {
		Instructions string `yaml:"instructions"`
		Reply        struct {
			Questions map[string]RubricQuestion `yaml:"questions"`
			Group     map[string]RubricQuestion `yaml:"group"`
			Habit     string                    `yaml:"habit"`
			Habits    map[string]string         `yaml:"habits"`
			Weights   *ReplyWeightsOverride     `yaml:"weights"`
			Again     *AgainConfigOverride      `yaml:"again"`
		} `yaml:"reply"`
		Group struct {
			Questions map[string]RubricQuestion `yaml:"questions"`
		} `yaml:"group"`
		Questions map[string]struct {
			Description string `yaml:"description"`
			Criteria    any    `yaml:"criteria"`
		} `yaml:"questions"`
	} `yaml:"rubric"`
	Reply struct {
		Habit   string                `yaml:"habit"`
		Habits  map[string]string     `yaml:"habits"`
		Weights *ReplyWeightsOverride `yaml:"weights"`
		Again   *AgainConfigOverride  `yaml:"again"`
	} `yaml:"reply"`
}

// ParsePerceptionRubric parses `shared/skills/perception/SKILL.md` frontmatter (`context-engine/decision-context.ts:461-485`).
func ParsePerceptionRubric(raw, agentID string) (*PerceptionRubric, error) {
	return ParsePerceptionRubricWithShipped(raw, "", agentID, nil)
}

// ParsePerceptionRubricWithShipped parses `raw` and deep-merges missing reply fields from `shipped`
// (`context-engine/decision-context.ts:470-487`). If the reply section is unreadable/invalid and `shipped`
// is provided, invokes `onUnreadable` and retains `shipped`'s reply part.
func ParsePerceptionRubricWithShipped(raw, shippedRaw, agentID string, onUnreadable func(error)) (*PerceptionRubric, error) {
	fm, err := unmarshalSkillFrontmatterStrict[perceptionSkillFrontmatter](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(fm.Rubric.Instructions) == "" {
		return nil, fmt.Errorf("perception skill missing rubric.instructions")
	}
	var baseReply *PerceptionRubric
	if strings.TrimSpace(shippedRaw) != "" && shippedRaw != raw {
		if sp, serr := ParsePerceptionRubricWithShipped(shippedRaw, "", "", nil); serr == nil {
			baseReply = sp
		}
	}
	ver := strings.TrimSpace(fm.Metadata.RubricVersion)
	if ver == "" {
		ver = "30"
	}
	groupQs := fm.Rubric.Reply.Group
	if len(groupQs) == 0 {
		groupQs = fm.Rubric.Group.Questions
	}
	pr := &PerceptionRubric{
		Version:        ver,
		Instructions:   strings.TrimSpace(fm.Rubric.Instructions),
		ReplyQuestions: cloneRubricQuestions(fm.Rubric.Reply.Questions),
		GroupQuestions: cloneRubricQuestions(groupQs),
		Questions:      make(map[string]RubricQuestion),
		Habit:          HabitOrdinary,
		Weights:        DefaultReplyWeights(),
		Again:          DefaultAgainConfig(),
	}
	if baseReply != nil {
		pr.ReplyQuestions = mergeRubricQuestions(baseReply.ReplyQuestions, pr.ReplyQuestions)
		pr.GroupQuestions = mergeRubricQuestions(baseReply.GroupQuestions, pr.GroupQuestions)
		pr.Habit = baseReply.Habit
		if len(baseReply.Habits) > 0 {
			pr.Habits = make(map[string]Habit, len(baseReply.Habits))
			for k, v := range baseReply.Habits {
				pr.Habits[k] = v
			}
		}
		pr.Weights = baseReply.Weights
		pr.Again = baseReply.Again
	}
	replyErr := error(nil)
	weights := fm.Rubric.Reply.Weights
	if weights == nil {
		weights = fm.Reply.Weights
	}
	if weights != nil {
		merged := mergeReplyWeights(pr.Weights, *weights)
		if err := validateReplyWeights(merged); err != nil {
			replyErr = err
		} else {
			pr.Weights = merged
		}
	}
	again := fm.Rubric.Reply.Again
	if again == nil {
		again = fm.Reply.Again
	}
	if again != nil {
		merged := mergeAgainConfig(pr.Again, *again)
		if err := validateAgainConfig(merged); err != nil {
			if replyErr == nil {
				replyErr = err
			}
		} else {
			pr.Again = merged
		}
	}
	hStr := strings.ToUpper(strings.TrimSpace(fm.Rubric.Reply.Habit))
	if hStr == "" {
		hStr = strings.ToUpper(strings.TrimSpace(fm.Reply.Habit))
	}
	if hStr != "" {
		switch Habit(hStr) {
		case HabitSlow, HabitOrdinary, HabitFloods:
			pr.Habit = Habit(hStr)
		default:
			if replyErr == nil {
				replyErr = fmt.Errorf("invalid reply.habit %q", hStr)
			}
		}
	}
	habits := fm.Rubric.Reply.Habits
	if len(habits) == 0 {
		habits = fm.Reply.Habits
	}
	if len(habits) > 0 {
		if pr.Habits == nil {
			pr.Habits = make(map[string]Habit, len(habits))
		}
		for id, rawH := range habits {
			switch h := Habit(strings.ToUpper(strings.TrimSpace(rawH))); h {
			case HabitSlow, HabitOrdinary, HabitFloods:
				pr.Habits[id] = h
			default:
				if replyErr == nil {
					replyErr = fmt.Errorf("invalid reply.habits[%s] %q", id, rawH)
				}
			}
		}
	}
	if replyErr != nil {
		if baseReply != nil {
			if onUnreadable != nil {
				onUnreadable(replyErr)
			}
			pr.ReplyQuestions = cloneRubricQuestions(baseReply.ReplyQuestions)
			pr.GroupQuestions = cloneRubricQuestions(baseReply.GroupQuestions)
			pr.Habit = baseReply.Habit
			pr.Habits = baseReply.Habits
			pr.Weights = baseReply.Weights
			pr.Again = baseReply.Again
		} else {
			return nil, replyErr
		}
	}
	if agentID != "" && len(pr.Habits) > 0 {
		if ah, ok := pr.Habits[agentID]; ok {
			pr.Habit = ah
		}
	}
	for k, q := range fm.Rubric.Questions {
		if k == "response_latency" {
			pr.LatencyDescription = strings.TrimSpace(q.Description)
			if arr, ok := q.Criteria.([]any); ok {
				for _, el := range arr {
					if m, ok := el.(map[string]any); ok {
						mins := 0.0
						switch v := m["minutes"].(type) {
						case int:
							mins = float64(v)
						case float64:
							mins = v
						}
						desc, _ := m["description"].(string)
						pr.LatencyAnchors = append(pr.LatencyAnchors, LatencyAnchor{
							Minutes:     mins,
							Description: strings.TrimSpace(desc),
						})
					}
				}
			}
			continue
		}
		if cm, ok := q.Criteria.(map[string]any); ok {
			crit := make(map[string]string, len(cm))
			for ck, cv := range cm {
				if s, ok := cv.(string); ok {
					crit[ck] = strings.TrimSpace(s)
				}
			}
			pr.Questions[k] = RubricQuestion{
				Description: strings.TrimSpace(q.Description),
				Criteria:    crit,
			}
		}
	}
	return pr, nil
}

func cloneRubricQuestions(in map[string]RubricQuestion) map[string]RubricQuestion {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]RubricQuestion, len(in))
	for k, q := range in {
		var crit map[string]string
		if len(q.Criteria) > 0 {
			crit = make(map[string]string, len(q.Criteria))
			for ck, cv := range q.Criteria {
				crit[ck] = cv
			}
		}
		out[k] = RubricQuestion{Description: q.Description, Criteria: crit}
	}
	return out
}

func mergeRubricQuestions(base, ov map[string]RubricQuestion) map[string]RubricQuestion {
	out := cloneRubricQuestions(base)
	if out == nil {
		out = make(map[string]RubricQuestion, len(ov))
	}
	for k, q := range ov {
		cur := out[k]
		if strings.TrimSpace(q.Description) != "" {
			cur.Description = q.Description
		}
		if len(q.Criteria) > 0 {
			if cur.Criteria == nil {
				cur.Criteria = make(map[string]string, len(q.Criteria))
			}
			for ck, cv := range q.Criteria {
				cur.Criteria[ck] = cv
			}
		}
		out[k] = cur
	}
	return out
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func validateReplyWeights(w ReplyWeights) error {
	vals := []float64{
		w.Talk, w.Ask, w.Stuck, w.None, w.Some, w.Friend, w.Compels, w.Spark,
		w.Slow, w.Floods, w.No, w.Peek, w.FloodsPeek, w.TiresFrom, w.PerText,
		w.FloodsPerText, w.TiresMost, w.PerChat, w.ChatsMost, w.Ease, w.Bar,
		w.GroupFrom, w.PerLine, w.PerOwn, w.OutsiderOwn, w.Closed,
	}
	for _, v := range vals {
		if !finite(v) {
			return fmt.Errorf("reply.weights contains non-finite value")
		}
	}
	if w.Holds < 0 {
		return fmt.Errorf("reply.weights.holds must be >= 0")
	}
	return nil
}

func validateAgainConfig(a AgainConfig) error {
	if len(a.Minutes) == 0 {
		return fmt.Errorf("reply.again.minutes must be non-empty")
	}
	for _, m := range a.Minutes {
		if !finite(m) || m < 0 {
			return fmt.Errorf("reply.again.minutes contains invalid value %v", m)
		}
	}
	for _, v := range []float64{a.Ask, a.Talk, a.Slow, a.Compels, a.None} {
		if !finite(v) || v < 0 {
			return fmt.Errorf("reply.again contains invalid multiplier %v", v)
		}
	}
	return nil
}

func mergeReplyWeights(base ReplyWeights, ov ReplyWeightsOverride) ReplyWeights {
	if ov.Talk != nil {
		base.Talk = *ov.Talk
	}
	if ov.Ask != nil {
		base.Ask = *ov.Ask
	}
	if ov.Stuck != nil {
		base.Stuck = *ov.Stuck
	}
	if ov.None != nil {
		base.None = *ov.None
	}
	if ov.Some != nil {
		base.Some = *ov.Some
	}
	if ov.Friend != nil {
		base.Friend = *ov.Friend
	}
	if ov.Compels != nil {
		base.Compels = *ov.Compels
	}
	if ov.Spark != nil {
		base.Spark = *ov.Spark
	}
	if ov.Slow != nil {
		base.Slow = *ov.Slow
	}
	if ov.Floods != nil {
		base.Floods = *ov.Floods
	}
	if ov.No != nil {
		base.No = *ov.No
	}
	if ov.Peek != nil {
		base.Peek = *ov.Peek
	}
	if ov.FloodsPeek != nil {
		base.FloodsPeek = *ov.FloodsPeek
	}
	if ov.TiresFrom != nil {
		base.TiresFrom = *ov.TiresFrom
	}
	if ov.PerText != nil {
		base.PerText = *ov.PerText
	}
	if ov.FloodsPerText != nil {
		base.FloodsPerText = *ov.FloodsPerText
	}
	if ov.TiresMost != nil {
		base.TiresMost = *ov.TiresMost
	}
	if ov.PerChat != nil {
		base.PerChat = *ov.PerChat
	}
	if ov.ChatsMost != nil {
		base.ChatsMost = *ov.ChatsMost
	}
	if ov.Ease != nil {
		base.Ease = *ov.Ease
	}
	if ov.Bar != nil {
		base.Bar = *ov.Bar
	}
	if ov.GroupFrom != nil {
		base.GroupFrom = *ov.GroupFrom
	}
	if ov.PerLine != nil {
		base.PerLine = *ov.PerLine
	}
	if ov.PerOwn != nil {
		base.PerOwn = *ov.PerOwn
	}
	if ov.OutsiderOwn != nil {
		base.OutsiderOwn = *ov.OutsiderOwn
	}
	if ov.Closed != nil {
		base.Closed = *ov.Closed
	}
	if ov.Holds != nil {
		base.Holds = *ov.Holds
	}
	return base
}

func mergeAgainConfig(base AgainConfig, ov AgainConfigOverride) AgainConfig {
	if len(ov.Minutes) > 0 {
		base.Minutes = append([]float64(nil), ov.Minutes...)
	}
	if ov.Ask != nil {
		base.Ask = *ov.Ask
	}
	if ov.Talk != nil {
		base.Talk = *ov.Talk
	}
	if ov.Slow != nil {
		base.Slow = *ov.Slow
	}
	if ov.Compels != nil {
		base.Compels = *ov.Compels
	}
	if ov.None != nil {
		base.None = *ov.None
	}
	return base
}
