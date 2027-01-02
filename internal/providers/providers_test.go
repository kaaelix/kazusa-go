package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/models"
)

func TestProvidersCustomPauseAndHTTP(t *testing.T) {
	urls, err := BaseURLs("localhost:11434")
	if err != nil || urls[0] != "http://localhost:11434/v1" {
		t.Fatalf("expected http localhost/v1, got %+v err=%v", urls, err)
	}
	pub, err := BaseURLs("api.example.com")
	if err != nil || pub[0] != "https://api.example.com/v1" {
		t.Fatalf("expected https public/v1, got %+v err=%v", pub, err)
	}
	if !SameServer("http://127.0.0.1:8080/v1/chat/completions", "127.0.0.1:8080") {
		t.Fatal("expected SameServer true for matching endpoint")
	}

	listed, ok := ListedModels(map[string]any{
		"data": []any{
			map[string]any{"id": "gpt-4o", "context_length": float64(128000), "architecture": map[string]any{"input_modalities": []any{"text", "image"}}},
			map[string]any{"id": "bge-m3", "type": "embedding"},
			map[string]any{"id": "jev-mini"},
		},
	})
	if !ok || len(listed) != 3 {
		t.Fatalf("expected 3 listed models, got %+v", listed)
	}
	byID := map[string]CustomModel{}
	for _, m := range listed {
		byID[m.ID] = m
	}
	if byID["gpt-4o"].Use != "chat" || !byID["gpt-4o"].Pictures || byID["bge-m3"].Use != "memory" || byID["jev-mini"].Use != "decision" {
		t.Fatalf("unexpected model classification: %+v", byID)
	}

	if msg := KeyProblem(ProviderEntry{ID: "openrp", Label: "OpenRP"}, models.ProviderCatalogInfo{Status: "auth-rejected"}, ""); !strings.Contains(msg, "rejected this key") {
		t.Fatalf("unexpected KeyProblem: %q", msg)
	}

	// Custom server lookup + HTTP route test.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "local-llm"}}})
	}))
	defer srv.Close()

	savedKeys := map[string]string{}
	customs := []CustomProvider{}
	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{
		Entries: []ProviderEntry{{ID: "openai", Label: "OpenAI", EnvVars: []string{"OPENAI_API_KEY"}}},
		ReadKey: func(p string) (string, bool) { k, ok := savedKeys[p]; return k, ok },
		SaveKey: func(p, k string) error { savedKeys[p] = k; return nil },
		RemoveKey: func(p string) error { delete(savedKeys, p); return nil },
		ListCustom: func() []CustomProvider { return customs },
		SaveCustom: func(p CustomProvider, k string) error {
			savedKeys[p.ID] = k
			customs = append(customs, p)
			return nil
		},
		LookUp: func(ctx context.Context, addr, key string) LookupResult { return LookUp(ctx, addr, key, srv.Client()) },
	})

	rec := httptest.NewRecorder()
	body := `{"label":"My Local","address":"` + srv.URL + `","models":[{"id":"local-llm","name":"Local LLM","use":"chat"}]}`
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/providers/custom", strings.NewReader(body)))
	if rec.Code != 200 || len(customs) != 1 || customs[0].ID != "custom-1" {
		t.Fatalf("custom save failed: %d %s", rec.Code, rec.Body.String())
	}
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest("GET", "/kazusa/providers", nil))
	if getRec.Code != 200 || !strings.Contains(getRec.Body.String(), "custom-1") {
		t.Fatalf("providers list failed: %d %s", getRec.Code, getRec.Body.String())
	}
}

func TestListedModelsThinkingLevelsAndSSEStreaming(t *testing.T) {
	// 1. ListedModels parses thinkingLevels & thinkingDefault (camelCase + snake_case).
	listed, ok := ListedModels(map[string]any{
		"data": []any{
			map[string]any{
				"id":               "reasoner-a",
				"thinking_levels":  []any{"off", "low", "high"},
				"thinking_default": "low",
			},
			map[string]any{
				"id": "reasoner-b",
				"supported_thinking_levels": []any{
					map[string]any{"id": "adaptive", "label": "Adaptive"},
				},
				"default_thinking_level": "adaptive",
			},
			map[string]any{"id": "plain-chat"},
		},
	})
	if !ok || len(listed) != 3 {
		t.Fatalf("unexpected listed models: %+v", listed)
	}
	byID := map[string]CustomModel{}
	for _, m := range listed {
		byID[m.ID] = m
	}
	if len(byID["reasoner-a"].ThinkingLevels) != 3 || byID["reasoner-a"].ThinkingDefault != "low" {
		t.Fatalf("expected reasoner-a thinking metadata, got %+v", byID["reasoner-a"])
	}
	if len(byID["reasoner-b"].ThinkingLevels) != 1 || byID["reasoner-b"].ThinkingLevels[0].ID != "adaptive" || byID["reasoner-b"].ThinkingDefault != "adaptive" {
		t.Fatalf("expected reasoner-b thinking metadata, got %+v", byID["reasoner-b"])
	}
	if len(byID["plain-chat"].ThinkingLevels) != 0 {
		t.Fatalf("expected plain-chat to have no invented thinkingLevels, got %+v", byID["plain-chat"].ThinkingLevels)
	}

	// 2. OpenAI SSE streaming with chunked tool_calls delta reassembly + usage chunk + JSON fallback.
	callNum := 0
	var deltas []string
	var seenStreamFlag bool
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if b, ok := body["stream"].(bool); ok && b {
			seenStreamFlag = true
		}
		callNum++
		if callNum == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"weather\",\"arguments\":\"\\\"Tokyo\\\"}\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		if callNum == 2 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Sunny \"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"22C\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":4}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		// Third call: non-SSE JSON fallback.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "json-fallback-ok"}}},
			"usage":   map[string]any{"prompt_tokens": 7, "completion_tokens": 3},
		})
	}))
	defer sseSrv.Close()

	client := NewClient(1)
	res, err := client.ChatWithToolsCompacting(
		context.Background(),
		sseSrv.URL+"/v1",
		"k",
		"gpt-test",
		[]ChatMessage{{Role: "user", Content: "weather?"}},
		[]ToolDef{{Name: "get_weather", Description: "weather", Parameters: map[string]any{"type": "object"}}},
		func(_ context.Context, name, args string) (string, error) {
			if name != "get_weather" || args != `{"city":"Tokyo"}` {
				t.Fatalf("reassembled tool call mismatch: name=%q args=%q", name, args)
			}
			return `{"temp":22}`, nil
		},
		128,
		3,
		"",
		CompactionConfig{
			Stream:      true,
			OnTextDelta: func(d string) { deltas = append(deltas, d) },
		},
	)
	if err != nil {
		t.Fatalf("SSE tool loop failed: %v", err)
	}
	if !seenStreamFlag {
		t.Fatal("expected stream:true in outbound payload")
	}
	if res.Reply != "Sunny 22C" || strings.Join(deltas, "") != "Sunny 22C" {
		t.Fatalf("unexpected reply/deltas: reply=%q deltas=%v", res.Reply, deltas)
	}
	if res.PromptToks != 30 || res.CompToks != 9 {
		t.Fatalf("unexpected SSE token totals: %+v", res)
	}

	// Verify JSON fallback when server answers application/json despite stream:true.
	fbRes, err := client.ChatWithToolsCompacting(
		context.Background(),
		sseSrv.URL+"/v1",
		"k",
		"gpt-test",
		[]ChatMessage{{Role: "user", Content: "hi"}},
		nil,
		nil,
		64,
		1,
		"",
		CompactionConfig{Stream: true},
	)
	if err != nil || fbRes.Reply != "json-fallback-ok" || fbRes.PromptToks != 7 {
		t.Fatalf("JSON fallback failed: res=%+v err=%v", fbRes, err)
	}

	// 3. Anthropic SSE accumulator reassembles text_delta, input_json_delta, and token usage.
	var aDeltas []string
	acc := newAnthropicStreamAcc(func(d string) { aDeltas = append(aDeltas, d) })
	acc.onEvent("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":42,"cache_read_input_tokens":10,"cache_creation_input_tokens":5}}}`)
	acc.onEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	acc.onEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi "}}`)
	acc.onEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"there"}}`)
	acc.onEvent("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"speak","input":{}}}`)
	acc.onEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"msg\":"}}`)
	acc.onEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"yo\"}"}}`)
	acc.onEvent("message_delta", `{"type":"message_delta","usage":{"output_tokens":11}}`)
	choices, usage := acc.finish()
	if len(choices) != 1 || choices[0].Message.Content == nil || *choices[0].Message.Content != "Hi there" {
		t.Fatalf("unexpected Anthropic choices: %+v", choices)
	}
	if len(choices[0].Message.ToolCalls) != 1 || choices[0].Message.ToolCalls[0].Function.Name != "speak" || choices[0].Message.ToolCalls[0].Function.Arguments != `{"msg":"yo"}` {
		t.Fatalf("unexpected Anthropic tool call: %+v", choices[0].Message.ToolCalls)
	}
	if usage.PromptTokens != 42 || usage.CompletionTokens != 11 || usage.CacheReadInputTokens != 10 || usage.CacheCreationInputTokens != 5 {
		t.Fatalf("unexpected Anthropic usage: %+v", usage)
	}
}
