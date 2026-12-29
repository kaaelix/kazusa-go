package memory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestEmbeddingModelsAndHTTP(t *testing.T) {
	svc := memory.NewEmbeddingModelsService(memory.EmbeddingModelsDeps{
		Configured:    memory.ConfiguredChoice(memory.DefaultMemoryConfig().Embedding),
		KeyConfigured: func(p string) bool { return p == "openrouter" },
		Progress:      func() memory.EmbeddingProgress { return memory.EmbeddingProgress{Embedded: 3, Total: 5} },
	})
	mux := http.NewServeMux()
	svc.RegisterHTTP(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/models/embedding", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"openrouter/openai/text-embedding-3-small"`) {
		t.Fatalf("GET embedding models failed: %d %s", rec.Code, rec.Body.String())
	}

	// Selecting unavailable provider returns 409
	b, _ := json.Marshal(map[string]string{"ref": "google/gemini-embedding-001"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/models/embedding/select", bytes.NewReader(b)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 for missing key, got %d", rec.Code)
	}
}

func TestOpenAIBatchEmbedder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 1, "embedding": []float32{0, 1}},
				{"index": 0, "embedding": []float32{1, 0}},
			},
			"usage": map[string]int{"prompt_tokens": 7},
		})
	}))
	defer srv.Close()

	var outcome string
	var tokens int
	emb := memory.NewOpenAIBatchEmbedder(srv.URL, "test-model", "test-model", func() string { return "sk-test" }, func(o string, _, _, tok int) {
		outcome = o
		tokens = tok
	})
	vecs := memory.EmbedQueries(context.Background(), emb, []string{"first", "", "second"}, nil)
	if outcome != "ok" || tokens != 7 || vecs[0][0] != 1 || vecs[1] != nil || vecs[2][1] != 1 {
		t.Fatalf("unexpected embed result: outcome=%q tok=%d vecs=%v", outcome, tokens, vecs)
	}
}

func TestFormSplitComposeMembership(t *testing.T) {
	spot := memory.PageSpot{ID: "kazusa", Kind: "person", Personal: false}
	src := "---\nname: Kazusa\naliases: [Cat]\nin:\n  ass: member\nseen: \"2026-01-01\"\n---\n\n# Kazusa\n\nLead text.\n\n## Public\n\nLikes sweets.\n\n## Secret\n\nKnown by: kazusa\n\nQuiet past.\n"
	form := memory.SplitPage(src, spot)
	if form.Fields.Name != "Kazusa" || !strings.Contains(form.Only, "Quiet past.") || !strings.Contains(form.Close, "Likes sweets.") {
		t.Fatalf("unexpected split: %+v", form)
	}
	form.Fields.Name = "Kyouyama Kazusa"
	composed := memory.ComposePage(src, form, false, spot)
	if !strings.Contains(composed, "name: Kyouyama Kazusa") || !strings.Contains(composed, "Kazusa") || !strings.Contains(composed, "Known by: kazusa") {
		t.Fatalf("unexpected compose:\n%s", composed)
	}
	mem := memory.WithMembership(src, "band", []string{"band"}, markdown.LevelClose)
	if !strings.Contains(mem, "band: close") {
		t.Fatalf("unexpected membership:\n%s", mem)
	}
}

func TestRenderOnYourMindAndRoster(t *testing.T) {
	canon := markdown.Page{
		ID:      "yoshimi",
		Kind:    "person",
		Name:    "Ibaragi Yoshimi",
		Summary: "Short-tempered sweets lover.",
		Lead:    "Short-tempered sweets lover. Always arguing with Kazusa.",
	}
	own := markdown.Page{
		ID:          "yoshimi",
		Kind:        "person",
		Name:        "Yoshimi",
		Frontmatter: markdown.Frontmatter{Relation: "clubmate"},
		Notes:       []markdown.Note{{Date: "2026-12-01", Source: "told by airi", Certainty: "sure", Text: "She hid the pudding."}},
		OpenThreads: []string{"Ask about the cake recipe"},
	}
	e := memory.RenderEntityInput{
		ID:        "yoshimi",
		World:     &canon,
		Personal:  &own,
		Knowledge: memory.Knowledge{Depth: memory.DepthFamiliar},
		Signals:   []memory.RetrievalSignal{memory.SigMention},
	}
	nameOf := func(id string) string {
		if id == "airi" {
			return "Kurimura Airi"
		}
		return id
	}
	txt, ids := memory.RenderOnYourMind([]memory.RenderEntityInput{e}, memory.RenderOptions{
		MaxTokens: 2000,
		NameOf:    nameOf,
	})
	if len(ids) != 1 || !strings.Contains(txt, "Kurimura Airi told you: She hid the pudding.") {
		t.Fatalf("unexpected render:\n%s", txt)
	}
	roster := memory.RenderRoster([]markdown.Page{own}, 10, func(string) string { return "Ibaragi Yoshimi" }, map[string]float64{"yoshimi": 2.0}, map[string]bool{})
	if roster != "Ibaragi Yoshimi `yoshimi` (clubmate)" {
		t.Fatalf("unexpected roster: %q", roster)
	}
}
