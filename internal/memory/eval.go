package memory

import (
	"fmt"
	"math"
	"strings"
)

// RetrievalCase mirrors `RetrievalCase` in kazusa-ref `memory/eval.ts`.
type RetrievalCase struct {
	Agent       string
	Prompt      string
	Task        string
	Now         int64
	QueryVector  []float32
	QueryVectors [][]float32
	From        [2]string // [name, id]
	Text        string
	Here        []string
	Awaiting    []string
	Expect      []string
	Forbid      []string
	First       string
	Depth       map[string]Depth
	Shows       []string
	Hides       []string
	MaxFull     *int
}

// CaseResult mirrors `CaseResult` in kazusa-ref `memory/eval.ts`.
type CaseResult struct {
	Failures []string
	IDs      []string
	Text     string
	Tokens   int
}

func estimateEvalTokens(s string) int {
	return int(math.Ceil(float64(len([]rune(s))) / 4.0))
}

// PromptOf mirrors `promptOf` in kazusa-ref `memory/eval.ts`.
func PromptOf(tc RetrievalCase) string {
	if tc.Prompt != "" {
		return tc.Prompt
	}
	name, id := tc.From[0], tc.From[1]
	if name == "" {
		name = "Someone"
	}
	if id == "" {
		id = "someone"
	}
	return fmt.Sprintf("[Tue 16:00]\n- [%s `%s` Tue 16:00] (chat:direct:%s): %s", name, id, id, tc.Text)
}

// RunCaseFull runs `tc` against the live `MemoryIndex` + `RetrieveFull` (`memory/eval.ts`).
func RunCaseFull(mi *MemoryIndex, tc RetrievalCase) CaseResult {
	req := BrainRequest(tc.Agent, PromptOf(tc), tc.Task, tc.Here, tc.Awaiting, tc.Now)
	if len(tc.QueryVectors) > 0 {
		req.QueryVectors = tc.QueryVectors
	} else if len(tc.QueryVector) > 0 {
		req.QueryVector = tc.QueryVector
	}
	inputs := RetrieveFull(mi, req)
	wm := mi.World()
	nameOf := func(id string) string {
		if p, ok := wm.Pages[id]; ok {
			return p.Name
		}
		return id
	}
	text, ids := RenderOnYourMind(inputs, RenderOptions{
		MaxTokens: DefaultMemoryConfig().MaxTokens,
		Estimate:  estimateEvalTokens,
		NameOf:    nameOf,
	})
	failures := make([]string, 0)
	hasID := func(target string) bool {
		for _, id := range ids {
			if id == target {
				return true
			}
		}
		return false
	}
	for _, want := range tc.Expect {
		if !hasID(want) {
			failures = append(failures, fmt.Sprintf("missed %s", want))
		}
	}
	for _, ban := range tc.Forbid {
		if hasID(ban) {
			failures = append(failures, fmt.Sprintf("leaked %s", ban))
		}
	}
	if tc.First != "" && (len(ids) == 0 || ids[0] != tc.First) {
		got := "nothing"
		if len(ids) > 0 {
			got = ids[0]
		}
		failures = append(failures, fmt.Sprintf("first was %s, not %s", got, tc.First))
	}
	for target, wantDepth := range tc.Depth {
		got := Depth("absent")
		for _, inp := range inputs {
			if inp.ID == target {
				got = inp.Knowledge.Depth
				break
			}
		}
		if got != wantDepth {
			failures = append(failures, fmt.Sprintf("%s at %s, not %s", target, got, wantDepth))
		}
	}
	for _, s := range tc.Shows {
		if !strings.Contains(text, s) {
			failures = append(failures, fmt.Sprintf("does not show %q", s))
		}
	}
	for _, h := range tc.Hides {
		if strings.Contains(text, h) {
			failures = append(failures, fmt.Sprintf("shows %q", h))
		}
	}
	if tc.MaxFull != nil {
		full := 0
		for _, ln := range strings.Split(text, "\n") {
			if ln != "" && !strings.HasPrefix(ln, "Also:") && !strings.HasPrefix(ln, "  - ") {
				full++
			}
		}
		if full > *tc.MaxFull {
			failures = append(failures, fmt.Sprintf("%d full entries", full))
		}
	}
	return CaseResult{
		Failures: failures,
		IDs:      ids,
		Text:     text,
		Tokens:   estimateEvalTokens(text),
	}
}

// RunCase mirrors `runCase` in kazusa-ref `memory/eval.ts`.
func RunCase(wm *WorldModel, idx *IndexDB, tc RetrievalCase) CaseResult {
	seeds := append([]string(nil), tc.Here...)
	seeds = append(seeds, tc.Awaiting...)
	if tc.From[1] != "" {
		seeds = append(seeds, tc.From[1])
	}
	entities := Retrieve(wm, idx, RetrieveRequest{
		AgentID:    tc.Agent,
		Stimulus:   PromptOf(tc),
		Seeds:      seeds,
		MaxResults: 16,
	})
	inputs := make([]RenderEntityInput, len(entities))
	for i, e := range entities {
		p := e.Page
		inputs[i] = RenderEntityInput{
			ID:        e.ID,
			World:     &p,
			Knowledge: e.Knowledge,
			Signals:   e.Signals,
		}
	}
	nameOf := func(id string) string {
		if p, ok := wm.Pages[id]; ok {
			return p.Name
		}
		return id
	}
	text, ids := RenderOnYourMind(inputs, RenderOptions{
		MaxTokens: DefaultMemoryConfig().MaxTokens,
		Estimate:  estimateEvalTokens,
		NameOf:    nameOf,
	})
	failures := make([]string, 0)
	hasID := func(target string) bool {
		for _, id := range ids {
			if id == target {
				return true
			}
		}
		return false
	}
	for _, id := range tc.Expect {
		if !hasID(id) {
			failures = append(failures, "missed "+id)
		}
	}
	for _, id := range tc.Forbid {
		if hasID(id) {
			failures = append(failures, "leaked "+id)
		}
	}
	if tc.First != "" && (len(ids) == 0 || ids[0] != tc.First) {
		got := "nothing"
		if len(ids) > 0 {
			got = ids[0]
		}
		failures = append(failures, fmt.Sprintf("first was %s, not %s", got, tc.First))
	}
	for id, want := range tc.Depth {
		got := Depth("")
		for _, e := range entities {
			if e.ID == id {
				got = e.Knowledge.Depth
				break
			}
		}
		if got != want {
			gotStr := string(got)
			if gotStr == "" {
				gotStr = "absent"
			}
			failures = append(failures, fmt.Sprintf("%s at %s, not %s", id, gotStr, want))
		}
	}
	for _, w := range tc.Shows {
		if !strings.Contains(text, w) {
			failures = append(failures, fmt.Sprintf("does not show %q", w))
		}
	}
	for _, w := range tc.Hides {
		if strings.Contains(text, w) {
			failures = append(failures, fmt.Sprintf("shows %q", w))
		}
	}
	if tc.MaxFull != nil {
		full := 0
		for _, line := range strings.Split(text, "\n") {
			if line != "" && !strings.HasPrefix(line, "Also:") && !strings.HasPrefix(line, "  - ") {
				full++
			}
		}
		if full > *tc.MaxFull {
			failures = append(failures, fmt.Sprintf("%d full entries", full))
		}
	}
	return CaseResult{
		Failures: failures,
		IDs:      ids,
		Text:     text,
		Tokens:   estimateEvalTokens(text),
	}
}

// Spoken mirrors `spoken` in kazusa-ref `memory/eval.ts`.
func Spoken(tc RetrievalCase) string {
	return SpokenText(PromptOf(tc))
}
