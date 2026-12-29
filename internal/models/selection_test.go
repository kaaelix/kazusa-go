package models

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestModelSelectionStore(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "mod.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ms := NewSelectionStore(st)
	if _, err := ms.Update("", ModelSelection{Model: "openrouter/deepseek-chat", Thinking: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.Update("kazusa", ModelSelection{Model: "groq/llama-3.3-70b"}); err != nil {
		t.Fatal(err)
	}
	eff := ms.Read("kazusa")
	if eff.Model != "groq/llama-3.3-70b" || eff.Thinking != "low" {
		t.Fatalf("expected merged override+world, got %+v", eff)
	}
	provs := ms.PickedProviders()
	if len(provs) != 2 {
		t.Fatalf("expected 2 picked providers, got %v", provs)
	}
}
