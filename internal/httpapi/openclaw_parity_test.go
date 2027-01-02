package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
)

func TestOpenClawCompactionHooksRegistered(t *testing.T) {
	hasBefore, hasAfter := false, false
	for _, h := range runtime.AllHooks {
		if h == runtime.HookBeforeCompaction {
			hasBefore = true
		}
		if h == runtime.HookAfterCompaction {
			hasAfter = true
		}
	}
	if !hasBefore || !hasAfter {
		t.Fatalf("expected before_compaction and after_compaction in runtime.AllHooks, got before=%v after=%v", hasBefore, hasAfter)
	}
}

func TestCallJevSystemOneEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("expected /v1/systemone, got %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
		}
		var body struct {
			Model     string         `json:"model"`
			State     map[string]any `json:"state"`
			Questions map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode systemone body: %v", err)
		}
		if body.Model != "jev-1.14.0" || body.State["msg"] != "coffee?" || len(body.Questions) != 3 {
			t.Errorf("invalid systemone payload: %+v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-1.14.0",
			"answers": map[string]any{
				"need":     map[string]any{"type": "choice", "choice": "ASK", "probabilities": map[string]any{"NOTHING": 0.1, "ASK": 0.9}},
				"pull":     map[string]any{"type": "choice", "choice": "FRIEND", "probabilities": map[string]any{"NONE": 0.1, "FRIEND": 0.9}},
				"tune_out": map[string]any{"type": "noul", "noul": 0.1},
			},
			"usage": map[string]any{"input_tokens": 420, "output_tokens": 95, "cost": 0.0012},
		})
	}))
	defer srv.Close()

	out := decisions.Call(context.Background(), srv.Client(), decisions.JevRoute{
		Provider: "custom", Model: "jev-1.14.0", URL: srv.URL + "/v1/systemone", Own: srv.URL,
	}, "test-key", decisions.Batch{
		State: map[string]any{"msg": "coffee?"},
		Questions: map[string]decisions.Question{
			"need":     {Type: "choice", Instructions: "Need?", Criteria: map[string]string{"NOTHING": "none", "ASK": "question"}},
			"pull":     {Type: "choice", Instructions: "Pull?", Criteria: map[string]string{"NONE": "none", "FRIEND": "friend"}},
			"tune_out": {Type: "boolean", Instructions: "Tune out?"},
		},
	}, nil)
	if !out.OK {
		t.Fatalf("decisions.Call failed: %+v", out)
	}
	if out.Answers["need"].Choice != "ASK" || out.Answers["pull"].Choice != "FRIEND" || out.Answers["tune_out"].ProbabilityTrue >= 0.5 {
		t.Fatalf("unexpected parsed SystemOne answers: %+v", out.Answers)
	}
	cost, hasCost := decisions.Billed(out.Usage)
	if out.Usage == nil || out.Usage.InputTokens != 420 || out.Usage.OutputTokens != 95 || !hasCost || cost < 0.001 {
		t.Fatalf("unexpected parsed SystemOne usage: %+v", out.Usage)
	}
}
