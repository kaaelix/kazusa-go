package location

import (
	"strings"
	"testing"
)

func TestLocationKnowledgeJudgmentPagesAndMapEdit(t *testing.T) {
	wm := NewWorldMap()
	wm.AddPlace(PlaceNode{ID: "cafe", Name: "Kivotos Cafe", Aliases: []string{"Sweets Shop"}})
	found := PlacesNamedIn(wm, "Let's meet at the sweets shop!")
	if len(found) != 1 || found[0] != "cafe" {
		t.Fatalf("expected cafe match, got %v", found)
	}

	r1 := SeededRoll([]any{"arona", "door", 100})
	r2 := SeededRoll([]any{"arona", "door", 100})
	if r1 != r2 || r1 < 0 || r1 >= 1 {
		t.Fatalf("unexpected seeded roll: %v vs %v", r1, r2)
	}

	src := "---\nname: Old Cafe\nplace_id: cafe\nparent: campus\nhome: cafe\n---\n\n# Old Cafe\nVisit [[cafe|the cafe]].\n"
	ren := RenamedText(src, map[string]string{"cafe": "bistro"})
	if !strings.Contains(ren, "place_id: bistro") || !strings.Contains(ren, "[[bistro|the cafe]]") {
		t.Fatalf("unexpected renamed text:\n%s", ren)
	}
	unlinked := WithoutLinks(src, "cafe", "Old Cafe", nil)
	if !strings.Contains(unlinked, "Visit the cafe.") {
		t.Fatalf("unexpected unlinked text:\n%s", unlinked)
	}
	rep := WithoutPlace(src, "cafe", "campus")
	if !strings.Contains(rep, "home: campus") {
		t.Fatalf("unexpected reparented text:\n%s", rep)
	}
	pos, err := WithPosition(src, 12.5, 34.0, "main")
	if err != nil || !strings.Contains(pos, `map: { plane: "main", x: 12.5, y: 34 }`) {
		t.Fatalf("unexpected position text: %s err=%v", pos, err)
	}
	named, err := WithName(src, "Old Cafe", "New Bistro")
	if err != nil || !strings.Contains(named, "# New Bistro") {
		t.Fatalf("unexpected named text: %s err=%v", named, err)
	}
}
