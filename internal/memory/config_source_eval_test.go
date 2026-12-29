package memory_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestMemoryConfigValidate(t *testing.T) {
	cfg := memory.DefaultMemoryConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default memory config invalid: %v", err)
	}
	bad := cfg
	bad.Familiarity.Decay = 1.0
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for decay=1.0")
	}
}

func TestMemorySourceCRUDAndConflict(t *testing.T) {
	root := t.TempDir()
	// New layout default
	if d := memory.PageDirectory(root, memory.WikiKindPerson, false); d != "characters" {
		t.Fatalf("got %q, want characters", d)
	}
	// Legacy entities/ layout
	_ = os.MkdirAll(filepath.Join(root, "entities"), 0o755)
	if d := memory.PageDirectory(root, memory.WikiKindPerson, false); d != filepath.Join("entities", "characters") {
		t.Fatalf("got %q, want entities/characters", d)
	}
	if d := memory.PageDirectory(root, memory.WikiKindConcept, true); d != filepath.Join("entities", "places") {
		t.Fatalf("got %q, want entities/places", d)
	}

	var noted string
	saved, err := memory.SaveSource(root, memory.SaveSourceInput{
		ID:      "tea-club",
		Kind:    memory.WikiKindConcept,
		Text:    "# Tea Club",
		HasBase: true,
		Base:    nil,
	}, func(file, text string) { noted = text })
	if err != nil {
		t.Fatalf("save failed: %v", err)
	}
	if !saved.Exists || saved.Text != "# Tea Club\n" || noted != "# Tea Club\n" || saved.Hash == nil {
		t.Fatalf("unexpected saved: %+v noted=%q", saved, noted)
	}

	// Wrong base hash triggers SourceConflict
	wrong := "deadbeef"
	_, err = memory.SaveSource(root, memory.SaveSourceInput{
		ID:      "tea-club",
		Text:    "overwrite",
		HasBase: true,
		Base:    &wrong,
	}, nil)
	var conflict *memory.SourceConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("expected SourceConflict, got %v", err)
	}

	// Delete with matching hash succeeds
	if _, err := memory.DeleteSource(root, memory.DeleteSourceInput{
		ID:      "tea-club",
		HasBase: true,
		Base:    saved.Hash,
	}); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	after := memory.ReadSource(root, "tea-club", memory.WikiKindConcept)
	if after.Exists || after.Hash != nil {
		t.Fatalf("expected gone after delete, got %+v", after)
	}
}
