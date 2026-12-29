package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestChatWithToolsMultiTurn(t *testing.T) {
	var step atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = w.Write([]byte(`{
				"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{
					"id":"call_1","type":"function","function":{"name":"update_mood","arguments":"{\"mood\":\"happy\"}"}
				}]}}],
				"usage":{"prompt_tokens":10,"completion_tokens":5}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"choices":[{"message":{"role":"assistant","content":"Done, I feel happy now!"}}],
			"usage":{"prompt_tokens":15,"completion_tokens":7}
		}`))
	}))
	defer srv.Close()

	cl := NewClient(2)
	res, err := cl.ChatWithTools(
		context.Background(),
		srv.URL,
		"k",
		"Argon",
		[]ChatMessage{{Role: "user", Content: "Be happy"}},
		[]ToolDef{{Name: "update_mood", Description: "Set mood", Parameters: map[string]any{"type": "object"}}},
		func(_ context.Context, name, args string) (string, error) {
			if name != "update_mood" {
				t.Fatalf("unexpected tool %s", name)
			}
			return "mood updated from " + args, nil
		},
		256,
		4,
	)
	if err != nil {
		t.Fatalf("ChatWithTools failed: %v", err)
	}
	if res.Reply != "Done, I feel happy now!" {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "update_mood" {
		t.Fatalf("expected 1 tool call logged, got %+v", res.ToolCalls)
	}
	if res.PromptToks != 25 || res.CompToks != 12 {
		t.Fatalf("expected accumulated tokens (25,12), got (%d,%d)", res.PromptToks, res.CompToks)
	}
}

func TestChatWithToolsRetriesTransient502AndRespectsStopAfterTurn(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "c1",
						"type": "function",
						"function": map[string]any{
							"name":      "send_message",
							"arguments": `{"text":"hi"}`,
						},
					}},
				},
			}},
		})
	}))
	defer srv.Close()

	cl := NewClient(2)
	sends := 0
	res, err := cl.ChatWithToolsCompacting(
		context.Background(), srv.URL, "", "test-model",
		[]ChatMessage{{Role: "user", Content: "ping"}},
		[]ToolDef{{Name: "send_message", Parameters: map[string]any{"type": "object"}}},
		func(_ context.Context, name, _ string) (string, error) {
			if name == "send_message" {
				sends++
			}
			return `{"status":"delivered"}`, nil
		},
		128, 10, "",
		CompactionConfig{
			StopAfterTurn: func(_ int, names []string) bool {
				return sends >= 2
			},
		},
	)
	if err != nil {
		t.Fatalf("expected transient 502 retry + StopAfterTurn success, got err=%v", err)
	}
	if sends != 2 || len(res.ToolCalls) != 2 {
		t.Fatalf("expected loop stopped cleanly after 2 sends, got sends=%d calls=%d", sends, len(res.ToolCalls))
	}
}
