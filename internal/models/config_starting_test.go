package models

import "testing"

func TestPreferredAndStartingModel(t *testing.T) {
	cfg := DefaultModelsConfig()
	cands := []Candidate{
		{Provider: "openrouter", ID: "z-ai/glm-5.3-flash", Name: "Z.ai: GLM 5.3 Flash", Ref: "openrouter/z-ai/glm-5.3-flash", Available: true},
		{Provider: "openrp", ID: "glm-5.3-flash", Name: "GLM 5.3 Flash", Ref: "openrp/glm-5.3-flash", Available: true},
		{Provider: "custom-a", ID: "local-1", Name: "Local 1", Ref: "custom-a/local-1", Available: true},
	}
	best, ok := Preferred(cands, cfg.Chat, cfg.Providers)
	if !ok || best.Provider != "openrp" {
		t.Fatalf("expected openrp ranked first, got ok=%v %+v", ok, best)
	}
	if got := StartingModel(cands, cfg, "chat", []string{"custom-a"}); got != "openrp/glm-5.3-flash" {
		t.Fatalf("unexpected starting chat model: %q", got)
	}
	fallback := StartingModel(cands[2:], cfg, "chat", []string{"custom-a"})
	if fallback != "custom-a/local-1" {
		t.Fatalf("expected custom provider fallback, got %q", fallback)
	}
	if got := StartingModel(cands[2:], cfg, "console", []string{"custom-a"}); got != "" {
		t.Fatalf("expected empty console fallback, got %q", got)
	}
}
