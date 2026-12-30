package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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
				"need":     map[string]any{"type": "choice", "choice": "ASK"},
				"pull":     map[string]any{"type": "choice", "choice": "FRIEND"},
				"tune_out": map[string]any{"type": "noul", "noul": 0.1},
			},
			"usage": map[string]any{"input_tokens": 420, "output_tokens": 95, "cost": 0.0012},
		})
	}))
	defer srv.Close()

	ans, ju, err := callJevEvaluate(context.Background(), srv.URL+"/v1/systemone", "test-key", "jev-1.14.0", `{"msg":"coffee?"}`, map[string]any{
		"need":     map[string]any{"type": "choice", "instructions": "Need?", "criteria": map[string]string{"NOTHING": "none", "ASK": "question"}},
		"pull":     map[string]any{"type": "choice", "instructions": "Pull?", "criteria": map[string]string{"NONE": "none", "FRIEND": "friend"}},
		"tune_out": map[string]any{"type": "noul", "instructions": "Tune out?"},
	})
	if err != nil {
		t.Fatalf("callJevEvaluate failed: %v", err)
	}
	if jevAnswerChoice(ans, "need") != "ASK" || jevAnswerChoice(ans, "pull") != "FRIEND" || jevAnswerBool(ans, "tune_out") {
		t.Fatalf("unexpected parsed SystemOne answers: %+v", ans)
	}
	if ju.InputTokens != 420 || ju.OutputTokens != 95 || !ju.HasCost || ju.Cost < 0.001 {
		t.Fatalf("unexpected parsed SystemOne usage: %+v", ju)
	}
}
