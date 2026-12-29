package models

import "testing"

func TestCatalogModelsAndPictureModels(t *testing.T) {
	noTools := false
	avail := true
	p := ModelsListPayload{
		Models: []RawModel{
			{Provider: "openrouter", ID: "m1", Name: "M1", SupportsTools: &noTools, Input: []string{"text", "image"}},
			{Provider: "openrouter", ID: "m2", Name: "M2", Available: &avail, Input: []string{"text"}, ThinkingLevels: []ThinkingOption{{ID: "low", Label: "Low"}, {ID: "ultra", Label: "Ultra"}}},
			{Provider: "claude-cli", ID: "m3", Name: "M3", UnavailableReason: "missing-auth", Input: []string{"text", "image"}},
		},
		PendingProviders: []string{"openrouter"},
	}
	cat := CatalogModels(p, map[string]string{"openrouter/m2": "Fast"})
	if len(cat) != 1 || cat[0].Alias != "Fast" || len(cat[0].ThinkingLevels) != 1 {
		t.Fatalf("unexpected catalog models: %+v", cat)
	}
	pics := PictureModels(p)
	if len(pics) != 1 || pics[0].ID != "m1" {
		t.Fatalf("unexpected picture models: %+v", pics)
	}
	if info := ProviderInCatalog(p, "openrouter"); !info.Pending || info.Models != 1 {
		t.Fatalf("unexpected provider info: %+v", info)
	}
}
