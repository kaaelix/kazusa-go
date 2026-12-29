package memory

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSpellingAndEditDistance(t *testing.T) {
	if EditDistance("kazsua", "kazusa", 2) != 1 {
		t.Fatal("expected adjacent transposition distance 1")
	}
	if TypoCost("caturday", "saturday", 2) != 2 {
		t.Fatal("expected first-letter mismatch penalty +1")
	}
	hits := TyposOf("kazsua", []VocabTerm{{Term: "kazusa", Texts: 5}, {Term: "their", Texts: 100}})
	if len(hits) != 1 || hits[0].Match != `"kazusa"` {
		t.Fatalf("unexpected typo hits: %+v", hits)
	}
	joined := JoinsOf([]string{"kazu", "sa"}, func(s string) bool { return s == "kazusa" })
	if len(joined) != 1 || joined[0] != `"kazusa"` {
		t.Fatalf("unexpected joined hits: %+v", joined)
	}
}

func TestWritesHelpers(t *testing.T) {
	page := NewPage("Kazusa", "always known")
	page = WithField(page, "home", "cafe")
	page = WithNote(page, NewNote{Date: "2026-12-28", Source: "chat", Certainty: "sure", Text: "Likes tarts"})
	page = WithPlan(page, "2026-12-29", "Meet Reisa")
	if !strings.Contains(page, "home: cafe") || !strings.Contains(page, "Likes tarts") || !strings.Contains(page, "Meet Reisa") {
		t.Fatalf("unexpected page content:\n%s", page)
	}

	target := filepath.Join(t.TempDir(), "kazusa.md")
	if err := ApplyOperation(target, func(_ string, _ bool) string { return page }); err != nil {
		t.Fatal(err)
	}
}
