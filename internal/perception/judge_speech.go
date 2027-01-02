package perception

import (
	"context"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
)

type FloorJudgment string

const (
	FloorCutIn FloorJudgment = "CUT_IN"
	FloorNext  FloorJudgment = "NEXT"
	FloorWait  FloorJudgment = "WAIT"
)

// JudgeSpeech mirrors `judgeSpeech` in kazusa-ref `perception/perception.ts`.
// Decides whether a character wants to cut in, go next, or wait when someone else has the floor.
func (p *PerceptionEngine) JudgeSpeech(
	ctx context.Context,
	llm *providers.Client,
	baseURL, apiKey, model string,
	agentName, speakingWho, lineText string,
) FloorJudgment {
	if llm == nil || baseURL == "" || model == "" {
		return FloorNext
	}
	msgs := []providers.ChatMessage{
		{
			Role:    "system",
			Content: "You decide floor turn-taking in a group huddle. Reply ONLY with one word: CUT_IN, NEXT, or WAIT.",
		},
		{
			Role:    "user",
			Content: "Speaker waiting: " + agentName + "\nCurrently speaking: " + speakingWho + "\nLine wanting to say: " + lineText,
		},
	}
	raw, err := llm.ChatCompletion(ctx, baseURL, apiKey, model, msgs, 16)
	if err != nil {
		return FloorNext
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CUT_IN":
		return FloorCutIn
	case "WAIT":
		return FloorWait
	default:
		return FloorNext
	}
}

// JudgeSpeechWithRubric evaluates floor turn-taking (`CUT_IN` | `NEXT` | `WAIT`) using
// the perception rubric question & criteria when available (`perception.ts:2425-2495`).
func (p *PerceptionEngine) JudgeSpeechWithRubric(
	ctx context.Context,
	llm *providers.Client,
	baseURL, apiKey, model string,
	rubricInstr string,
	floorQ RubricQuestion,
	stateJSON string,
) FloorJudgment {
	if llm == nil || baseURL == "" || model == "" {
		return FloorNext
	}
	desc := strings.TrimSpace(floorQ.Description)
	if desc == "" {
		desc = "You are about to speak while someone else has the floor. Should you cut in now, take the next pause, or wait?"
	}
	var sys strings.Builder
	if strings.TrimSpace(rubricInstr) != "" {
		sys.WriteString(strings.TrimSpace(rubricInstr))
		sys.WriteString("\n\n")
	}
	sys.WriteString(desc)
	if len(floorQ.Criteria) > 0 {
		for _, k := range []string{"CUT_IN", "NEXT", "WAIT"} {
			if c := strings.TrimSpace(floorQ.Criteria[k]); c != "" {
				sys.WriteString("\n- " + k + ": " + c)
			}
		}
	}
	sys.WriteString("\n\nReply ONLY with one word: CUT_IN, NEXT, or WAIT.")
	raw, err := llm.ChatCompletion(ctx, baseURL, apiKey, model, []providers.ChatMessage{
		{Role: "system", Content: sys.String()},
		{Role: "user", Content: stateJSON},
	}, 16)
	if err != nil {
		return FloorNext
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CUT_IN":
		return FloorCutIn
	case "WAIT":
		return FloorWait
	default:
		return FloorNext
	}
}
