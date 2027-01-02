package stories

import (
	"fmt"
	"regexp"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
)

// Unjudged is a story to score: its full telling and the chat lines it came from.
type Unjudged struct {
	Told  string
	Lines string
}

// NewLine is a new bullet item added to a concept page, judged for belonging.
type NewLine struct {
	At   int
	Page string
	Is   string
	Name string
	Text string
}

const (
	judgmentLinesChars  = 14_000
	judgmentForeignProb = 0.2
	judgmentLevels      = 5
)

var reFillVar = regexp.MustCompile(`\{(\w+)\}`)

func fillTemplate(text string, values map[string]string) string {
	return reFillVar.ReplaceAllStringFunc(text, func(m string) string {
		key := m[1 : len(m)-1]
		if v, ok := values[key]; ok {
			return v
		}
		return m
	})
}

func storySlotName(i int) string {
	return string(rune('a' + i))
}

func sliceRunesN(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// QuestionsAbout builds the single decision batch for judging stories and page lines (`questionsAbout`).
func QuestionsAbout(
	stories []Unjudged,
	lines []NewLine,
	me string,
	skill contextengine.SkillDocument,
) (decisions.Batch, string, error) {
	if skill.Frontmatter == nil || skill.Frontmatter.Rubric == nil {
		return decisions.Batch{}, "", fmt.Errorf("story-judgment skill missing rubric frontmatter")
	}
	version, hasVer := skill.Frontmatter.Metadata["rubricVersion"].(string)
	if !hasVer {
		return decisions.Batch{}, "", fmt.Errorf("story-judgment rubric missing string rubricVersion")
	}
	rubric := skill.Frontmatter.Rubric
	instructions, _ := rubric["instructions"].(string)
	belongsTmpl, _ := rubric["belongs"].(string)
	rawQuestions, _ := rubric["questions"].(map[string]any)
	if instructions == "" || belongsTmpl == "" || len(rawQuestions) == 0 {
		return decisions.Batch{}, "", fmt.Errorf("story-judgment rubric incomplete")
	}

	// Validate all rubric questions upfront even when len(stories) == 0 (`stories/judgment.ts:64`).
	type validatedQ struct {
		desc   string
		levels []string
	}
	validated := make(map[string]validatedQ, len(Questions))
	for _, qName := range Questions {
		qMap, _ := rawQuestions[qName].(map[string]any)
		desc, _ := qMap["description"].(string)
		rawLevels, ok := qMap["levels"].([]any)
		if desc == "" || !ok || len(rawLevels) != judgmentLevels {
			return decisions.Batch{}, "", fmt.Errorf("story-judgment rubric question %q invalid", qName)
		}
		levels := make([]string, 0, len(rawLevels))
		for _, lv := range rawLevels {
			s, ok := lv.(string)
			if !ok || s == "" {
				return decisions.Batch{}, "", fmt.Errorf("story-judgment rubric question %q has invalid level", qName)
			}
			levels = append(levels, s)
		}
		validated[qName] = validatedQ{desc: desc, levels: levels}
	}

	questions := make(map[string]decisions.Question)
	for i := range stories {
		slot := storySlotName(i)
		for _, qName := range Questions {
			vq := validated[qName]
			questions[qName+"_"+slot] = decisions.Question{
				Type: "score",
				Instructions: fillTemplate(instructions+"\n\n"+vq.desc, map[string]string{
					"me":    me,
					"story": slot,
				}),
				Criteria: vq.levels,
			}
		}
	}
	for i, ln := range lines {
		questions[fmt.Sprintf("belongs_%d", i)] = decisions.Question{
			Type: "boolean",
			Instructions: fillTemplate(belongsTmpl, map[string]string{
				"page": ln.Page,
				"is":   ln.Is,
				"name": ln.Name,
				"text": ln.Text,
			}),
		}
	}

	storyState := make(map[string]any, len(stories))
	for i, st := range stories {
		storyState[storySlotName(i)] = map[string]string{
			"told":  st.Told,
			"lines": sliceRunesN(st.Lines, judgmentLinesChars),
		}
	}
	return decisions.Batch{
		State:     map[string]any{"stories": storyState},
		Questions: questions,
	}, version, nil
}

// JudgedResult holds parsed story scores and indices of lines that belong on another page.
type JudgedResult struct {
	Stories []Answers // nil element when any score is missing
	Foreign map[int]bool
}

// JudgedIn extracts story scores and foreign line indices from decision answers (`judgedIn`).
func JudgedIn(said map[string]decisions.Answer, storyCount, lineCount int) JudgedResult {
	storiesOut := make([]Answers, storyCount)
	for i := 0; i < storyCount; i++ {
		slot := storySlotName(i)
		ans := make(Answers, len(Questions))
		complete := true
		for _, qName := range Questions {
			a, ok := said[qName+"_"+slot]
			if !ok || a.Type != "score" {
				complete = false
				break
			}
			ans[qName] = a.Score
		}
		if complete {
			storiesOut[i] = ans
		}
	}
	foreign := make(map[int]bool)
	for i := 0; i < lineCount; i++ {
		a, ok := said[fmt.Sprintf("belongs_%d", i)]
		if ok && a.Type == "boolean" && a.ProbabilityTrue < judgmentForeignProb {
			foreign[i] = true
		}
	}
	return JudgedResult{
		Stories: storiesOut,
		Foreign: foreign,
	}
}
