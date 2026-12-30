package contextengine

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// CharacterFiles mirrors `CharacterFiles` in kazusa-ref `context-engine/decision-context.ts`.
type CharacterFiles struct {
	Identity string `json:"identity"`
	Soul     string `json:"soul"`
	Memory   string `json:"memory"`
}

// DecisionBudgetConfig mirrors the budget fields in `context-engine/config.ts`.
type DecisionBudgetConfig struct {
	DecisionMaxTokens         int
	DecisionIdentityMaxTokens int
	DecisionSoulMaxTokens     int
	DecisionMemoryMaxTokens   int
	DecisionHistoryMaxTokens  int
	DecisionWikiMaxTokens     int
	DecisionBrainMaxTokens    int
	DecisionStimulusMaxTokens int
}

// DefaultDecisionBudget mirrors the exact defaults in kazusa-ref `context-engine/config.ts`.
func DefaultDecisionBudget() DecisionBudgetConfig {
	return DecisionBudgetConfig{
		DecisionMaxTokens:         24_000,
		DecisionIdentityMaxTokens: 1_000,
		DecisionSoulMaxTokens:     4_000,
		DecisionMemoryMaxTokens:   1_000,
		DecisionHistoryMaxTokens:  1_600,
		DecisionWikiMaxTokens:     800,
		DecisionBrainMaxTokens:    800,
		DecisionStimulusMaxTokens: 512,
	}
}

var reFirstH2 = regexp.MustCompile(`(?m)^## `)

// ReadCharacterFiles mirrors `readCharacterFiles` in `context-engine/decision-sources.ts`.
// Splits the character wiki card at the first `## ` heading into Identity and Soul,
// and reads up to 128 KB of MEMORY.md.
func ReadCharacterFiles(workspace, card string) CharacterFiles {
	var mem string
	if workspace != "" {
		p := workspace + string(os.PathSeparator) + "MEMORY.md"
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			if f, err := os.Open(p); err == nil {
				buf := make([]byte, 128*1024)
				n, _ := f.Read(buf)
				_ = f.Close()
				mem = string(buf[:n])
			}
		}
	}
	if card == "" {
		return CharacterFiles{Memory: mem}
	}
	loc := reFirstH2.FindStringIndex(card)
	if loc == nil {
		return CharacterFiles{Identity: strings.TrimSpace(card), Memory: mem}
	}
	return CharacterFiles{
		Identity: strings.TrimSpace(card[:loc[0]]),
		Soul:     strings.TrimSpace(card[loc[0]:]),
		Memory:   mem,
	}
}

// DecisionContextRequest holds inputs for AssembleDecisionContext.
type DecisionContextRequest struct {
	AgentID              string
	SimTimeMS            int64
	BrainStatus          string // "idle" | "busy_thinking"
	CurrentAttention     string
	Files                CharacterFiles
	RecentChannelContext []string
	PersonalWiki         []string
	PendingQueue         []string
	IncomingBundle       []string
	StructuredIncoming   []map[string]any
	CurrentActivity      map[string]any
	Conversations        []map[string]any
	Phone                map[string]any
	QuietIn              map[string]any
	CurrentSpeech        map[string]any
	Speech               map[string]any
	QueuedReview         bool
	Config               DecisionBudgetConfig
}

// AssembleDecisionContext mirrors the budget-enforcing compaction loop of `assembleDecisionContext`.
func AssembleDecisionContext(req DecisionContextRequest) (map[string]any, error) {
	cfg := req.Config
	if cfg.DecisionMaxTokens <= 0 {
		cfg = DefaultDecisionBudget()
	}
	budget := cfg.DecisionMaxTokens - 512
	if budget < 256 {
		budget = 256
	}
	wiki := make([]string, 0, len(req.PersonalWiki))
	if len(req.PersonalWiki) > 0 {
		per := minInt(cfg.DecisionWikiMaxTokens, budget/8) / len(req.PersonalWiki)
		for _, a := range req.PersonalWiki {
			wiki = append(wiki, TruncateText(a, per))
		}
	}
	hist := append([]string(nil), req.RecentChannelContext...)
	pending := append([]string(nil), req.PendingQueue...)
	var curAttn any
	if req.BrainStatus == "busy_thinking" {
		curAttn = TruncateText(req.CurrentAttention, minInt(cfg.DecisionBrainMaxTokens, budget/8))
	}
	var incoming any = req.IncomingBundle
	if len(req.StructuredIncoming) > 0 {
		incoming = req.StructuredIncoming
	}
	result := map[string]any{
		"character": map[string]any{
			"id":       req.AgentID,
			"identity": TruncateText(req.Files.Identity, minInt(cfg.DecisionIdentityMaxTokens, budget/10)),
			"soul":     TruncateText(req.Files.Soul, minInt(cfg.DecisionSoulMaxTokens, budget/6)),
			"memory":   TruncateText(req.Files.Memory, minInt(cfg.DecisionMemoryMaxTokens, budget/6)),
		},
		"simulationTime":       FormatSimTime(req.SimTimeMS),
		"brainStatus":          req.BrainStatus,
		"currentAttention":     curAttn,
		"recentChannelContext": hist,
		"personalWiki":         wiki,
		"pendingQueue":         pending,
		"incomingBundle":       incoming,
	}
	if req.CurrentActivity != nil {
		result["currentActivity"] = req.CurrentActivity
	}
	if len(req.Conversations) > 0 {
		result["conversations"] = req.Conversations
	}
	if req.Phone != nil {
		result["phone"] = req.Phone
	}
	if req.QuietIn != nil {
		result["quietIn"] = req.QuietIn
	}
	if req.CurrentSpeech != nil {
		result["currentSpeech"] = req.CurrentSpeech
	}
	if req.Speech != nil {
		result["speech"] = req.Speech
	}
	if req.QueuedReview {
		result["queuedReview"] = true
	}
	fits := func() bool {
		b, _ := json.Marshal(result)
		return EstimateTokens(string(b)) <= budget
	}
	for !fits() {
		switch {
		case len(hist) > 0:
			hist = hist[:len(hist)-1]
			result["recentChannelContext"] = hist
		case len(pending) > 0:
			pending = pending[1:]
			result["pendingQueue"] = pending
		case len(wiki) > 0:
			wiki = wiki[:len(wiki)-1]
			result["personalWiki"] = wiki
		case curAttn != nil:
			curAttn = nil
			result["currentAttention"] = nil
		default:
			return nil, fmt.Errorf("decision evidence cannot fit budget %d", budget)
		}
	}
	return result, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
