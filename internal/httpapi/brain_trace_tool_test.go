package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

func TestBrainTraceToolCallNotMarkedTyped(t *testing.T) {
	srv := &Server{
		traces: perception.NewTraceRing(),
	}
	srv.traces.Add(perception.BrainTrace{
		AgentID:   "plana",
		RunID:     "run-1",
		SimTimeMS: 1799197000000,
		Choice:    "TOOL:speak",
		Provider:  "sera",
		Model:     "gemini",
		ToolCalls: []perception.BrainStep{{
			Type:   "tool",
			ID:     "call-1",
			Name:   "speak",
			Input:  `{"text":"[face=neutral] *glances toward the entrance*\nNo footsteps yet anyway.","to":["arona"]}`,
			Result: `{"status":"delivered"}`,
		}},
	})

	// Build transcript rows using the exact same conversion as ReadTranscriptRows in routes_real.go.
	list := srv.traces.List()
	if len(list) != 1 || len(list[0].ToolCalls) != 1 {
		t.Fatalf("unexpected trace list: %+v", list)
	}
	tr := list[0]
	blocks := make([]map[string]any, 0, len(tr.ToolCalls))
	for _, tc := range tr.ToolCalls {
		var args any = tc.Input
		if tc.Input != "" && json.Valid([]byte(tc.Input)) {
			var decoded any
			if json.Unmarshal([]byte(tc.Input), &decoded) == nil {
				args = decoded
			}
		}
		blocks = append(blocks, map[string]any{"type": "toolCall", "id": tc.ID, "name": tc.Name, "arguments": args})
	}
	rows := []perception.TranscriptRow{
		{
			EntryID: tr.RunID + ":call",
			TS:      tr.SimTimeMS,
			RunID:   tr.RunID,
			Role:    "assistant",
			Prov:    tr.Provider,
			Model:   tr.Model,
			Content: blocks,
		},
		{
			EntryID: tr.RunID + ":tr:call-1",
			TS:      tr.SimTimeMS,
			RunID:   tr.RunID,
			Role:    "toolResult",
			CallID:  "call-1",
			Content: tr.ToolCalls[0].Result,
		},
	}

	turns := perception.BrainTurns(rows)
	if len(turns) != 1 || len(turns[0].Calls) != 1 {
		t.Fatalf("expected 1 turn with 1 call, got %+v", turns)
	}
	call := turns[0].Calls[0]
	if call.Closing != "" {
		t.Fatalf("expected empty closing for real tool call, got %q", call.Closing)
	}
	if len(call.Steps) != 1 || call.Steps[0].Type != "tool" || call.Steps[0].Name != "speak" {
		t.Fatalf("expected tool step for speak, got %+v", call.Steps)
	}
	if call.Steps[0].Result != `{"status":"delivered"}` {
		t.Fatalf("expected delivered result, got %q", call.Steps[0].Result)
	}

	// Ensure HTTP handler compiles and serves 200.
	mux := http.NewServeMux()
	perception.RegisterBrainTraceHTTP(mux, perception.BrainTraceHTTPDeps{
		AgentIDs:           func() []string { return []string{"plana"} },
		ReadTranscriptRows: func(_, _ string) []perception.TranscriptRow { return rows },
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kazusa/brain/trace?id=plana", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}
