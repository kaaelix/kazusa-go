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
	Weights        ReplyWeights
	Again          AgainConfig
}

type perceptionSkillFrontmatter struct {
	Metadata struct {
		RubricVersion string `yaml:"rubricVersion"`
	} `yaml:"metadata"`
	Rubric struct {
		Instructions string `yaml:"instructions"`
		Reply        struct {
			Questions map[string]RubricQuestion `yaml:"questions"`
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
		Habit   string        `yaml:"habit"`
		Habits  map[string]string `yaml:"habits"`
		Weights *ReplyWeights `yaml:"weights"`
		Again   *AgainConfig  `yaml:"again"`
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
	pr := &PerceptionRubric{
		Version:        ver,
		Instructions:   strings.TrimSpace(fm.Rubric.Instructions),
		ReplyQuestions: fm.Rubric.Reply.Questions,
		GroupQuestions: fm.Rubric.Group.Questions,
		Questions:      make(map[string]RubricQuestion),
		Habit:          HabitOrdinary,
		Weights:        DefaultReplyWeights(),
		Again:          DefaultAgainConfig(),
	}
	if fm.Reply.Weights != nil {
		pr.Weights = *fm.Reply.Weights
	}
	if fm.Reply.Again != nil {
		pr.Again = *fm.Reply.Again
	}
	hStr := strings.ToUpper(strings.TrimSpace(fm.Reply.Habit))
	if agentID != "" && len(fm.Reply.Habits) > 0 {
		if ah := strings.ToUpper(strings.TrimSpace(fm.Reply.Habits[agentID])); ah != "" {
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
