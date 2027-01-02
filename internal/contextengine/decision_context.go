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
	StructuredPending    []map[string]any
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
	var pending any = append([]string(nil), req.PendingQueue...)
	pendingLen := len(req.PendingQueue)
	if len(req.StructuredPending) > 0 {
		sp := append([]map[string]any(nil), req.StructuredPending...)
		pending = sp
		pendingLen = len(sp)
	}
	if pendingLen == 0 {
		pending = []map[string]any{}
	}
	var curAttn any
	if req.BrainStatus == "busy_thinking" {
		attn := req.CurrentAttention
		if attn == "" {
			attn = "Current input unavailable"
		}
		curAttn = TruncateText(attn, minInt(cfg.DecisionBrainMaxTokens, budget/8))
	}
	var incoming any = req.IncomingBundle
	if len(req.StructuredIncoming) > 0 {
		incoming = req.StructuredIncoming
	}
	if incoming == nil {
		incoming = []map[string]any{}
	}
	var curSpeech any
	if req.CurrentSpeech != nil {
		curSpeech = req.CurrentSpeech
	}
	var curAct any
	if req.CurrentActivity != nil {
		curAct = req.CurrentActivity
	}
	convs := req.Conversations
	if convs == nil {
		convs = []map[string]any{}
	}
	var speech any
	if req.Speech != nil {
		speech = req.Speech
	}
	result := map[string]any{
		"character": map[string]any{
			"id":       req.AgentID,
			"identity": TruncateText(req.Files.Identity, minInt(cfg.DecisionIdentityMaxTokens, budget/10)),
			"soul":     TruncateText(req.Files.Soul, minInt(cfg.DecisionSoulMaxTokens, budget/6)),
			"memory":   TruncateText(req.Files.Memory, minInt(cfg.DecisionMemoryMaxTokens, budget/6)),
		},
		"simulationTime":       FormatSimTime(req.SimTimeMS),
		"currentActivity":      curAct,
		"brainStatus":          req.BrainStatus,
		"queuedReview":         req.QueuedReview,
		"currentAttention":     curAttn,
		"currentSpeech":        curSpeech,
		"conversations":        convs,
		"recentChannelContext": hist,
		"personalWiki":         wiki,
		"pendingQueue":         pending,
		"incomingBundle":       incoming,
		"speech":               speech,
	}
	if req.Phone != nil {
		result["phone"] = req.Phone
	}
	if req.QuietIn != nil {
		result["quietIn"] = req.QuietIn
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
		case pendingLen > 0:
			if sp, ok := pending.([]map[string]any); ok {
				sp = sp[1:]
				pending = sp
				pendingLen = len(sp)
			} else if ss, ok := pending.([]string); ok {
				ss = ss[1:]
				pending = ss
				pendingLen = len(ss)
			} else {
				pendingLen = 0
			}
			result["pendingQueue"] = pending
		case len(wiki) > 0:
			wiki = wiki[:len(wiki)-1]
			result["personalWiki"] = wiki
		case curAttn != nil:
			curAttn = nil
			result["currentAttention"] = nil
		case curSpeech != nil:
			curSpeech = nil
			result["currentSpeech"] = nil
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
