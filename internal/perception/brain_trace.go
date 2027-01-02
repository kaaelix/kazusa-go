package perception

import (
	"encoding/json"
	"fmt"
	"strings"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

const maxTraceTextChars = 8000

// BrainRunView mirrors `BrainRun` in `@kazusa/client` (#272).
type BrainRunView struct {
	Phase string `json:"phase"` // "waiting" | "working" | "thinking"
	Since int64  `json:"since,omitempty"`
	Model string `json:"model,omitempty"`
}

type RunFailure struct {
	Error    string `json:"error"`
	At       int64  `json:"at"`
	RunID    string `json:"runId"`
	Reason   string `json:"reason,omitempty"`
	Provider string `json:"provider,omitempty"`
}

type BrainUsage struct {
	Input      int      `json:"input"`
	Output     int      `json:"output"`
	CacheRead  int      `json:"cacheRead"`
	CacheWrite int      `json:"cacheWrite"`
	Total      int      `json:"total"`
	Reasoning  int      `json:"reasoning,omitempty"`
	Cost       *float64 `json:"cost,omitempty"`
}

type BrainStep struct {
	Type    string `json:"type"` // "thinking" | "text" | "tool"
	Text    string `json:"text,omitempty"`
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	Input   string `json:"input,omitempty"`
	Result  string `json:"result,omitempty"`
	IsError bool   `json:"isError,omitempty"`
}

type BrainCall struct {
	ID         string      `json:"id"`
	At         int64       `json:"at,omitempty"`
	Provider   string      `json:"provider,omitempty"`
	Model      string      `json:"model,omitempty"`
	StopReason string      `json:"stopReason,omitempty"`
	Error      string      `json:"error,omitempty"`
	Usage      *BrainUsage `json:"usage,omitempty"`
	Steps      []BrainStep `json:"steps"`
	Closing    string      `json:"closing,omitempty"` // "note" | "typed" | "silent"
}

type BrainTurn struct {
	ID      string        `json:"id"`
	At      int64         `json:"at,omitempty"`
	Prompts []string      `json:"prompts"`
	Calls   []BrainCall   `json:"calls"`
	Usage   *BrainUsage   `json:"usage,omitempty"`
	Run     *BrainRunView `json:"run,omitempty"`
	Error   string        `json:"error,omitempty"`
	Failure *RunFailure   `json:"failure,omitempty"`
}

type TranscriptRow struct {
	EntryID          string
	Role             string
	Content          any // string, []map[string]any, or []any
	TS               int64
	RunID            string
	SteerTargetRunID string
	Prov             string
	Model            string
	Stop             string
	ErrMsg           string
	CallID           string
	IsError          bool
	Usage            *BrainUsage
}

func clipTraceText(s string) string {
	r := []rune(s)
	if len(r) > maxTraceTextChars {
		return fmt.Sprintf("%s\n… (%d more characters)", string(r[:maxTraceTextChars]), len(r)-maxTraceTextChars)
	}
	return s
}

func addBrainUsage(sum, u *BrainUsage) *BrainUsage {
	if u == nil {
		return sum
	}
	if sum == nil {
		cp := *u
		return &cp
	}
	out := &BrainUsage{
		Input:      sum.Input + u.Input,
		Output:     sum.Output + u.Output,
		CacheRead:  sum.CacheRead + u.CacheRead,
		CacheWrite: sum.CacheWrite + u.CacheWrite,
		Total:      sum.Total + u.Total,
		Reasoning:  sum.Reasoning + u.Reasoning,
	}
	if sum.Cost != nil || u.Cost != nil {
		c := 0.0
		if sum.Cost != nil {
			c += *sum.Cost
		}
		if u.Cost != nil {
			c += *u.Cost
		}
		out.Cost = &c
	}
	return out
}

func traceTextOf(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []map[string]any:
		var parts []string
		for _, blk := range v {
			if txt, ok := blk["text"].(string); ok {
				parts = append(parts, txt)
			}
		}
		return strings.Join(parts, "\n")
	case []any:
		var parts []string
		for _, item := range v {
			if blk, ok := item.(map[string]any); ok {
				if txt, ok := blk["text"].(string); ok {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func traceStepsOf(content any) []BrainStep {
	if s, ok := content.(string); ok {
		if s == "" {
			return nil
		}
		return []BrainStep{{Type: "text", Text: clipTraceText(s)}}
	}
	var blocks []map[string]any
	switch v := content.(type) {
	case []map[string]any:
		blocks = v
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				blocks = append(blocks, m)
			}
		}
	default:
		return nil
	}
	var out []BrainStep
	for _, blk := range blocks {
		switch blk["type"] {
		case "thinking":
			txt, _ := blk["thinking"].(string)
			if txt == "" {
				txt, _ = blk["text"].(string)
			}
			if txt != "" {
				out = append(out, BrainStep{Type: "thinking", Text: clipTraceText(txt)})
			}
		case "text":
			if txt, _ := blk["text"].(string); txt != "" {
				out = append(out, BrainStep{Type: "text", Text: clipTraceText(txt)})
			}
		case "toolCall":
			id, _ := blk["id"].(string)
			name, _ := blk["name"].(string)
			if name == "" {
				name = "tool"
			}
			args := blk["arguments"]
			if args == nil {
				args = map[string]any{}
			}
			b, _ := json.MarshalIndent(args, "", "  ")
			out = append(out, BrainStep{Type: "tool", ID: id, Name: name, Input: clipTraceText(string(b))})
		}
	}
	return out
}

// BrainTurns is a 1:1 port of `brainTurns` in kazusa-ref `perception/brain-trace.ts`.
func BrainTurns(rows []TranscriptRow) []BrainTurn {
	var turns []BrainTurn
	toolPtrs := make(map[string]*BrainStep)

	var prompts []string
	var promptAt int64
	promptID := ""
	activeRunID := ""

	openTurn := func(id string, at int64) {
		tAt := promptAt
		if tAt == 0 {
			tAt = at
		}
		turnPrompts := []string{}
		if len(prompts) > 0 {
			turnPrompts = append(turnPrompts, prompts...)
		}
		turns = append(turns, BrainTurn{
			ID:      id,
			At:      tAt,
			Prompts: turnPrompts,
			Calls:   []BrainCall{},
		})
		prompts = nil
		promptAt = 0
		promptID = ""
	}

	for _, row := range rows {
		switch row.Role {
		case "user":
			if row.SteerTargetRunID != "" && len(turns) > 0 {
				if txt := traceTextOf(row.Content); txt != "" {
					turns[len(turns)-1].Prompts = append(turns[len(turns)-1].Prompts, clipTraceText(txt))
				}
				continue
			}
			if promptID != "" {
				openTurn("waiting:"+promptID, 0)
			}
			promptID = row.EntryID
			if txt := traceTextOf(row.Content); txt != "" {
				prompts = append(prompts, clipTraceText(txt))
			}
			promptAt = row.TS
		case "assistant":
			if len(turns) == 0 || row.RunID == "" || row.RunID != activeRunID {
				id := row.RunID
				if id == "" {
					id = row.EntryID
				}
				openTurn(id, row.TS)
			}
			activeRunID = row.RunID
			ti := len(turns) - 1
			if len(prompts) > 0 {
				turns[ti].Prompts = append(turns[ti].Prompts, prompts...)
				prompts = nil
				promptAt = 0
				promptID = ""
			}
			steps := traceStepsOf(row.Content)
			hasTool := false
			for _, st := range steps {
				if st.Type == "tool" {
					hasTool = true
					break
				}
			}
			closing := ""
			if !hasTool {
				closing = taskman.ClosingOf(traceTextOf(row.Content))
				if closing == "note" || closing == "typed" {
					for si := range steps {
						if steps[si].Type == "text" {
							steps[si].Text = taskman.WithoutSilent(steps[si].Text)
						}
					}
				}
			}
			call := BrainCall{
				ID:         row.EntryID,
				At:         row.TS,
				Provider:   row.Prov,
				Model:      row.Model,
				StopReason: row.Stop,
				Error:      row.ErrMsg,
				Usage:      row.Usage,
				Steps:      steps,
				Closing:    closing,
			}
			turns[ti].Calls = append(turns[ti].Calls, call)
			ci := len(turns[ti].Calls) - 1
			for si := range turns[ti].Calls[ci].Steps {
				st := &turns[ti].Calls[ci].Steps[si]
				if st.Type == "tool" && st.ID != "" {
					toolPtrs[st.ID] = st
				}
			}
			turns[ti].Usage = addBrainUsage(turns[ti].Usage, row.Usage)
		case "toolResult":
			if st, ok := toolPtrs[row.CallID]; ok {
				st.Result = clipTraceText(traceTextOf(row.Content))
				if row.IsError {
					st.IsError = true
				}
			}
		}
	}
	if promptID != "" {
		openTurn("waiting:"+promptID, 0)
	}
	return turns
}

// WithClosings merges persisted tool-free closing calls back into transcript turns
// (`withClosings` in kazusa-ref `perception/brain-trace.ts:255-280`).
func WithClosings(turns []BrainTurn, closings []Closing) []BrainTurn {
	told := append([]BrainTurn(nil), turns...)
	for _, cl := range closings {
		idx := -1
		for i := range told {
			if told[i].ID == cl.RunID {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i := len(told) - 1; i >= 0; i-- {
				if told[i].At <= cl.Call.At {
					idx = i
					break
				}
			}
			if idx < 0 || !strings.HasPrefix(told[idx].ID, "waiting:") {
				continue
			}
		}
		turn := told[idx]
		var last *BrainCall
		if len(turn.Calls) > 0 {
			last = &turn.Calls[len(turn.Calls)-1]
			hasTool := false
			for _, st := range last.Steps {
				if st.Type == "tool" {
					hasTool = true
					break
				}
			}
			if !hasTool {
				continue
			}
			if cl.Call.Closing != "note" && cl.Call.Closing != "typed" {
				continue
			}
		}
		turn.ID = cl.RunID
		turn.Calls = append(append([]BrainCall(nil), turn.Calls...), cl.Call)
		turn.Usage = addBrainUsage(turn.Usage, cl.Call.Usage)
		told[idx] = turn
	}
	return told
}

// WithRun attaches the live BrainRunView to the trailing turn when applicable
// (`withRun` in kazusa-ref `perception/brain-trace.ts:283-297`).
func WithRun(turns []BrainTurn, run *BrainRunView, runID string) []BrainTurn {
	out := append([]BrainTurn(nil), turns...)
	if run == nil || len(out) == 0 {
		return out
	}
	last := out[len(out)-1]
	waiting := run.Phase == "waiting"
	over := (waiting && run.Since == 0) || (len(last.Calls) > 0 && (waiting || (runID != "" && last.ID != runID)))
	if over {
		return out
	}
	cp := *run
	last.Run = &cp
	out[len(out)-1] = last
	return out
}

// WithFailure is a 1:1 port of `withFailure` in kazusa-ref `perception/brain-trace.ts:304-333`.
func WithFailure(turns []BrainTurn, failure *RunFailure) []BrainTurn {
	out := append([]BrainTurn(nil), turns...)
	if failure == nil {
		return out
	}
	var over, now []BrainTurn
	if len(out) > 0 && out[len(out)-1].Run != nil {
		over = append([]BrainTurn(nil), out[:len(out)-1]...)
		now = append([]BrainTurn(nil), out[len(out)-1:]...)
	} else {
		over = out
	}
	told := *failure
	told.RunID = ""
	target := -1
	for i := range over {
		if over[i].ID == failure.RunID {
			target = i
			break
		}
	}
	if target < 0 && len(over) > 0 && strings.HasPrefix(over[len(over)-1].ID, "waiting:") {
		target = len(over) - 1
	}
	if target >= 0 {
		recorded := false
		for _, c := range over[target].Calls {
			if c.Error != "" {
				recorded = true
				break
			}
		}
		if !recorded {
			over[target].Error = failure.Error
		}
		over[target].Failure = &told
		return append(over, now...)
	}
	over = append(over, BrainTurn{
		ID:      failure.RunID,
		At:      failure.At,
		Prompts: []string{},
		Calls:   []BrainCall{},
		Error:   failure.Error,
		Failure: &told,
	})
	return append(over, now...)
}
