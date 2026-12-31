package perception

import (
	"fmt"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

// RubricQuestion mirrors one choice question from `shared/skills/perception/SKILL.md`.
type RubricQuestion struct {
	Description string            `yaml:"description"`
	Criteria    map[string]string `yaml:"criteria"`
}

// LatencyAnchor mirrors one anchor in `rubric.questions.response_latency`.
type LatencyAnchor struct {
	Minutes     int    `yaml:"minutes"`
	Description string `yaml:"description"`
}

type PerceptionRubric struct {
	Version        string
	Instructions   string
	ReplyQuestions map[string]RubricQuestion
	GroupQuestions map[string]RubricQuestion
	Questions      map[string]RubricQuestion
	LatencyAnchors []LatencyAnchor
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
			Weights   *ReplyWeights             `yaml:"weights"`
			Again     *AgainConfig              `yaml:"again"`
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
		Habit   string            `yaml:"habit"`
		Habits  map[string]string `yaml:"habits"`
		Weights *ReplyWeights     `yaml:"weights"`
		Again   *AgainConfig      `yaml:"again"`
	} `yaml:"reply"`
}

// ParsePerceptionRubric parses `shared/skills/perception/SKILL.md` frontmatter (`context-engine/decision-context.ts:461-485`).
func ParsePerceptionRubric(raw, agentID string) (*PerceptionRubric, error) {
	fm, _, err := markdown.ReadFrontmatter[perceptionSkillFrontmatter](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(fm.Rubric.Instructions) == "" {
		return nil, fmt.Errorf("perception skill missing rubric.instructions")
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
		ReplyQuestions: fm.Rubric.Reply.Questions,
		GroupQuestions: groupQs,
		Questions:      make(map[string]RubricQuestion),
		Habit:          HabitOrdinary,
		Weights:        DefaultReplyWeights(),
		Again:          DefaultAgainConfig(),
	}
	// Merge YAML overrides over defaults (prefer `rubric.reply.*`, fall back to legacy top-level `reply.*`).
	weights := fm.Rubric.Reply.Weights
	if weights == nil {
		weights = fm.Reply.Weights
	}
	if weights != nil {
		pr.Weights = mergeReplyWeights(pr.Weights, *weights)
	}
	again := fm.Rubric.Reply.Again
	if again == nil {
		again = fm.Reply.Again
	}
	if again != nil {
		pr.Again = mergeAgainConfig(pr.Again, *again)
	}
	hStr := strings.ToUpper(strings.TrimSpace(fm.Rubric.Reply.Habit))
	if hStr == "" {
		hStr = strings.ToUpper(strings.TrimSpace(fm.Reply.Habit))
	}
	habits := fm.Rubric.Reply.Habits
	if len(habits) == 0 {
		habits = fm.Reply.Habits
	}
	if len(habits) > 0 {
		pr.Habits = make(map[string]Habit, len(habits))
		for id, rawH := range habits {
			switch h := Habit(strings.ToUpper(strings.TrimSpace(rawH))); h {
			case HabitSlow, HabitOrdinary, HabitFloods:
				pr.Habits[id] = h
			}
		}
	}
	if agentID != "" && len(habits) > 0 {
		if ah := strings.ToUpper(strings.TrimSpace(habits[agentID])); ah != "" {
			hStr = ah
		}
	}
	switch Habit(hStr) {
	case HabitSlow, HabitOrdinary, HabitFloods:
		pr.Habit = Habit(hStr)
	}
	for k, q := range fm.Rubric.Questions {
		if k == "response_latency" {
			if arr, ok := q.Criteria.([]any); ok {
				for _, el := range arr {
					if m, ok := el.(map[string]any); ok {
						mins := 0
						switch v := m["minutes"].(type) {
						case int:
							mins = v
						case float64:
							mins = int(v)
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

func mergeReplyWeights(base, ov ReplyWeights) ReplyWeights {
	if ov.Talk != 0 {
		base.Talk = ov.Talk
	}
	if ov.Ask != 0 {
		base.Ask = ov.Ask
	}
	if ov.Stuck != 0 {
		base.Stuck = ov.Stuck
	}
	if ov.None != 0 {
		base.None = ov.None
	}
	if ov.Some != 0 {
		base.Some = ov.Some
	}
	if ov.Friend != 0 {
		base.Friend = ov.Friend
	}
	if ov.Compels != 0 {
		base.Compels = ov.Compels
	}
	if ov.Spark != 0 {
		base.Spark = ov.Spark
	}
	if ov.Slow != 0 {
		base.Slow = ov.Slow
	}
	if ov.Floods != 0 {
		base.Floods = ov.Floods
	}
	if ov.No != 0 {
		base.No = ov.No
	}
	if ov.Peek != 0 {
		base.Peek = ov.Peek
	}
	if ov.FloodsPeek != 0 {
		base.FloodsPeek = ov.FloodsPeek
	}
	if ov.TiresFrom != 0 {
		base.TiresFrom = ov.TiresFrom
	}
	if ov.PerText != 0 {
		base.PerText = ov.PerText
	}
	if ov.FloodsPerText != 0 {
		base.FloodsPerText = ov.FloodsPerText
	}
	if ov.TiresMost != 0 {
		base.TiresMost = ov.TiresMost
	}
	if ov.PerChat != 0 {
		base.PerChat = ov.PerChat
	}
	if ov.ChatsMost != 0 {
		base.ChatsMost = ov.ChatsMost
	}
	if ov.Ease != 0 {
		base.Ease = ov.Ease
	}
	if ov.Bar != 0 {
		base.Bar = ov.Bar
	}
	if ov.GroupFrom != 0 {
		base.GroupFrom = ov.GroupFrom
	}
	if ov.PerLine != 0 {
		base.PerLine = ov.PerLine
	}
	if ov.PerOwn != 0 {
		base.PerOwn = ov.PerOwn
	}
	if ov.OutsiderOwn != 0 {
		base.OutsiderOwn = ov.OutsiderOwn
	}
	if ov.Closed != 0 {
		base.Closed = ov.Closed
	}
	if ov.Holds != 0 {
		base.Holds = ov.Holds
	}
	return base
}

func mergeAgainConfig(base, ov AgainConfig) AgainConfig {
	if len(ov.Minutes) > 0 {
		base.Minutes = ov.Minutes
	}
	if ov.Ask != 0 {
		base.Ask = ov.Ask
	}
	if ov.Talk != 0 {
		base.Talk = ov.Talk
	}
	if ov.Slow != 0 {
		base.Slow = ov.Slow
	}
	if ov.Compels != 0 {
		base.Compels = ov.Compels
	}
	if ov.None != 0 {
		base.None = ov.None
	}
	return base
}
