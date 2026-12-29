package perception

import (
	"encoding/json"
	"strings"
)

type ActionType string

const (
	ActionSpeak  ActionType = "speak"
	ActionMove   ActionType = "move"
	ActionTask   ActionType = "task"
	ActionSilent ActionType = "silent"
)

type TaskProposal struct {
	Type        string `json:"type"`
	Description string `json:"description"`
	Minutes     int    `json:"minutes"`
}

type TurnDecision struct {
	Action ActionType    `json:"action"`
	Say    string        `json:"say,omitempty"`
	MoveTo string        `json:"moveTo,omitempty"`
	Task   *TaskProposal `json:"task,omitempty"`
}

// ShouldWakeForTurn checks whether a character should take a turn given nearby actors and recent unread lines.
func ShouldWakeForTurn(nearbyCount int, hasRecentMsg bool, desireDepleted bool) bool {
	if hasRecentMsg {
		return true
	}
	if nearbyCount > 1 {
		return true
	}
	return desireDepleted
}

// ParseDecision extracts a structured TurnDecision from raw LLM output (tolerant of markdown fences).
func ParseDecision(raw string) TurnDecision {
	clean := strings.TrimSpace(raw)
	clean = strings.TrimPrefix(clean, "```json")
	clean = strings.TrimPrefix(clean, "```")
	clean = strings.TrimSuffix(clean, "```")
	clean = strings.TrimSpace(clean)

	start := strings.IndexByte(clean, '{')
	end := strings.LastIndexByte(clean, '}')
	if start >= 0 && end > start {
		var d TurnDecision
		if err := json.Unmarshal([]byte(clean[start:end+1]), &d); err == nil && d.Action != "" {
			return d
		}
	}
	if clean != "" {
		return TurnDecision{Action: ActionSpeak, Say: clean}
	}
	return TurnDecision{Action: ActionSilent}
}
