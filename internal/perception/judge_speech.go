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
