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
	if byID["gpt-4o"].Use != "chat" || !byID["gpt-4o"].Pictures || byID["bge-m3"].Use != "embedding" || byID["jev-mini"].Use != "decision" {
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
