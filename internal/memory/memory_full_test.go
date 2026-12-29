package memory

import (
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestAuditWritesExtAndRecollect(t *testing.T) {
	wm := NewWorldModel([]markdown.Page{
		{ID: "a", Kind: "person"},
		{ID: "b", Kind: "person"},
		{ID: "campus", Kind: "concept", Frontmatter: markdown.Frontmatter{PlaceID: "campus"}},
		{ID: "cafe", Kind: "concept", Frontmatter: markdown.Frontmatter{PlaceID: "cafe", Parent: "campus"}},
	})
	audit := AuditWorld(wm, []string{"a", "b"}, func(id string) map[string]markdown.Page {
		if id == "a" {
			return map[string]markdown.Page{
				"b": {ID: "b", Kind: "person"},
			}
		}
		return map[string]markdown.Page{
			"a": {ID: "a", Kind: "person"},
		}
	}, "arona")
	if len(audit.SocialGroups) != 1 || len(audit.SocialGroups[0]) != 2 {
		t.Fatalf("expected 1 connected group of 2, got %+v", audit.SocialGroups)
	}
	if audit.MapRoots["campus"] != 2 {
		t.Fatalf("expected 2 places under campus root, got %+v", audit.MapRoots)
	}

	raw := "---\nname: Reisa\n---\n\n# Reisa\nShe is loud and kind.\n\n## Notes\n\n- 2026-12-01 (always known, sure): Rival\n- 2026-12-10 (chat, sure): Recent\n- 2026-12-05 (chat, sure): Older\n"
	edited := WithViewEdit(raw, ViewEdit{Replace: "loud and kind", HasWith: true, With: "energetic and loyal"})
	if edited.Missing != "" || !strings.Contains(edited.Raw, "energetic and loyal") {
		t.Fatalf("unexpected view edit: %+v", edited)
	}
	capped := WithNoteCap(edited.Raw, 1)
	if !strings.Contains(capped, "Recent") || !strings.Contains(capped, "Rival") || strings.Contains(capped, "Older") {
		t.Fatalf("expected Recent + always-known Rival kept, Older dropped:\n%s", capped)
	}
	cues := ExtractNoteSourceCues("reisa", []NewNote{{Date: "2026-12-10", Source: "told by kazusa", Text: "Sweets"}}, 3)
	if len(cues) != 1 || len(cues[0].Speakers) != 2 || cues[0].Speakers[0] != "kazusa" {
		t.Fatalf("unexpected cues: %+v", cues)
	}
}
