package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResolveEffectiveCompactionReserveTokens(t *testing.T) {
	if got := ResolveEffectiveCompactionReserveTokens(10_000, 5_000); got != 2_500 {
		t.Fatalf("expected 25%% cap (2500), got %d", got)
	}
	if got := ResolveEffectiveCompactionReserveTokens(10_000, 1_000); got != 1_000 {
		t.Fatalf("expected uncapped reserve (1000), got %d", got)
	}
}

func TestChatWithToolsCompactingPreservesToolPairs(t *testing.T) {
	var calls atomic.Int32
	var sawCompactionSummary atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]any `json:"messages"`
			Tools    []any            `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode req: %v", err)
		}
		// Verify no orphaned `tool` message ever appears without a preceding assistant tool_calls.
		for i, m := range req.Messages {
			if role, _ := m["role"].(string); role == "tool" {
				if i == 0 {
					t.Errorf("orphaned tool message at index 0")
				} else {
					prevRole, _ := req.Messages[i-1]["role"].(string)
					if prevRole != "assistant" && prevRole != "tool" {
						t.Errorf("severed tool pair at index %d: prev role=%q", i, prevRole)
					}
				}
			}
			if content, _ := m["content"].(string); strings.Contains(content, "[Compaction Summary") {
				sawCompactionSummary.Store(true)
			}
		}
		// Summary call (no tools passed).
		if len(req.Tools) == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "- Compacted prior lookups cleanly."}}},
			})
			return
		}
		n := calls.Add(1)
		if n <= 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": nil,
						"tool_calls": []map[string]any{{
							"id":   "tc_" + string(rune('0'+n)),
							"type": "function",
							"function": map[string]any{
								"name":      "lookup",
								"arguments": `{"step":` + string(rune('0'+n)) + `}`,
							},
						}},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "Done after compaction."}}},
		})
	}))
	defer srv.Close()

	cl := NewClient(4)
	var beforeCount, afterCount int
	bigResult := strings.Repeat("detailed-record-entry ", 400) // ~2200 tokens per tool result
	res, err := cl.ChatWithToolsCompacting(
		context.Background(),
		srv.URL,
		"test-key",
		"test-model",
		[]ChatMessage{
			{Role: "system", Content: "Static system prompt."},
			{Role: "user", Content: "Run multi-step lookup."},
		},
		[]ToolDef{{Name: "lookup", Description: "Lookup", Parameters: map[string]any{"type": "object"}}},
		func(_ context.Context, name, args string) (string, error) {
			return bigResult, nil
		},
		256,
		6,
		"",
		CompactionConfig{
			ContextWindowTokens: 4_500,
			ReserveTokens:       1_000,
			OnBeforeCompact:     func(int) { beforeCount++ },
			OnAfterCompact:      func(_, _ int, _ string) { afterCount++ },
		},
	)
	if err != nil {
		t.Fatalf("ChatWithToolsCompacting failed: %v", err)
	}
	if res.Reply != "Done after compaction." {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}
	if res.Compactions == 0 || beforeCount == 0 || afterCount == 0 || !sawCompactionSummary.Load() {
		t.Fatalf("expected compaction to trigger (compactions=%d before=%d after=%d sawSummary=%v)", res.Compactions, beforeCount, afterCount, sawCompactionSummary.Load())
	}
}
