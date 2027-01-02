package decisions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDecisionsFormatsCatalogCallAndHTTP(t *testing.T) {
	batch := Batch{
		State: map[string]any{"msg": "hi"},
		Questions: map[string]Question{
			"wake":  {Type: "choice", Criteria: map[string]any{"WAKE": "reply", "IGNORE": "skip"}},
			"agree": {Type: "boolean", Criteria: map[string]any{"true": "yes", "false": "no"}},
		},
	}
	oa := RequestBody(FormatOpenAI, "gpt-6-luna", batch, true)
	if oa["input"] != `{"msg":"hi"}` {
		t.Fatalf("unexpected openai input: %+v", oa)
	}
	gg := RequestBody(FormatGoogle, "gemini-d", batch, true)
	if gg["input"] != `{"msg":"hi"}` {
		t.Fatalf("unexpected google input: %+v", gg)
	}

	models, ok := DecisionModelsIn(map[string]any{
		"data": []any{
			map[string]any{"id": "good/decider", "type": "decision"},
			map[string]any{"id": "morph/prism", "type": "decision"},
			map[string]any{"id": "old/decider", "type": "decision", "deprecated": float64(1)},
		},
	}, false, time.Now().UnixMilli())
	if !ok || len(models) != 1 || models[0].ID != "good/decider" {
		t.Fatalf("expected only good/decider, got %+v", models)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-latest",
			"answers": map[string]any{
				"wake":  map[string]any{"type": "choice", "choice": "WAKE", "probabilities": map[string]any{"WAKE": 0.9, "IGNORE": 0.1}},
				"agree": map[string]any{"type": "noul", "noul": 0.9},
			},
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 10, "cost": 0.002},
		})
	}))
	defer srv.Close()

	cb := &CircuitBreaker{}
	out := Call(context.Background(), srv.Client(), JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, cb)
	if !out.OK || out.Answers["wake"].Choice != "WAKE" || out.Answers["agree"].Type != "boolean" {
		t.Fatalf("unexpected Call outcome: %+v", out)
	}
	cost, ok := Billed(out.Usage)
	if !ok || cost != 0.002 {
		t.Fatalf("expected billed cost 0.002, got %v %v", cost, ok)
	}

	picked := ""
	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{
		KeyConfigured: func(p string) bool { return p == "openrouter" },
		GetPicked:     func() string { return picked },
		SetPicked:     func(r string) error { picked = r; return nil },
		Breaker:       cb,
		Failures:      NewFailureTracker(),
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/models/decision/select", strings.NewReader(`{"ref":"typesafe/jev-latest"}`)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 for missing key, got %d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest("POST", "/kazusa/models/decision/select", strings.NewReader(`{"ref":"openrouter/jev-latest"}`)))
	if rec2.Code != 200 || picked != "openrouter/jev-latest" {
		t.Fatalf("expected selection saved, got %d picked=%q", rec2.Code, picked)
	}
}

func TestScoreCriteriaMapSliceRegression(t *testing.T) {
	// Matches decision_gate.go and perception_wire.go response_latency criteria shape.
	scoreBatch := Batch{
		State: `{"msg":"hey"}`,
		Questions: map[string]Question{
			"response_latency": {
				Type:         "score",
				Instructions: "How soon?",
				Criteria: []map[string]any{
					{"minutes": 0.0, "description": "Immediately"},
					{"minutes": 1.0, "description": "Within a minute"},
					{"minutes": 5.0, "description": "A few minutes"},
				},
			},
		},
	}

	reqBody := RequestBody(FormatSystemOne, "jev-1.14.0", scoreBatch, true)
	qs := reqBody["questions"].(map[string]any)
	latQ := qs["response_latency"].(map[string]any)
	crit, ok := latQ["criteria"].([]string)
	if !ok || len(crit) != 3 || crit[0] != "Immediately" || crit[2] != "A few minutes" {
		t.Fatalf("expected 3 plain score descriptions, got %#v", latQ["criteria"])
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-1.14.0",
			"answers": map[string]any{
				"response_latency": map[string]any{
					"type":          "score",
					"score":         0.5,
					"probabilities": map[string]any{"0": 0.5, "1": 0.5, "2": 0.0},
				},
			},
		})
	}))
	defer srv.Close()

	cb := &CircuitBreaker{}
	out := Call(context.Background(), srv.Client(), JevRoute{Provider: "sera", Model: "jev-1.14.0", URL: srv.URL, Own: srv.URL}, "sk-test", scoreBatch, cb)
	if !out.OK {
		t.Fatalf("expected OK outcome for []map[string]any score criteria, got %+v", out)
	}
	if len(out.Answers["response_latency"].Scores) != 3 {
		t.Fatalf("expected 3 parsed score probabilities, got %+v", out.Answers["response_latency"].Scores)
	}
}
