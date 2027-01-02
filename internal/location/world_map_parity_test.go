package location

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestWave9ConfigJudgmentEncountersAndHTTPParity(t *testing.T) {
	// LocationConfig rejects NaN/Inf.
	cfg := DefaultLocationConfig("/tmp/wiki")
	cfg.PassWindowMinutes = math.NaN()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate error for NaN passWindowMinutes")
	}
	cfg2 := DefaultLocationConfig("/tmp/wiki")
	cfg2.Likelihood["even"] = math.Inf(1)
	if err := cfg2.Validate(); err == nil {
		t.Fatal("expected Validate error for +Inf likelihood")
	}

	// SeededRoll matches JSON.stringify (does not HTML-escape & / < / >).
	r1 := SeededRoll([]any{"a&b"})
	r2 := SeededRoll([]any{`a\u0026b`})
	if r1 == r2 {
		t.Fatal("expected literal '&' roll to differ from escaped '\\u0026'")
	}

	// Crossings returns non-nil slice when empty.
	if c := Crossings(ActorLocation{ID: "a"}, ActorLocation{ID: "b"}, 1000, 60_000); c == nil || len(c) != 0 {
		t.Fatalf("expected non-nil empty crossings slice, got %#v", c)
	}

	// ClientRecord preserves non-nil empty Legs and Noticed slices.
	cr := ClientRecord(LocationRecord{
		PlaceID: "cafe",
		Noticed: []string{},
		Trip:    &Trip{Legs: []Leg{}, To: "park"},
	})
	if cr.Noticed == nil || cr.Trip.Legs == nil {
		t.Fatalf("expected non-nil empty slices in ClientRecord, got %#v", cr)
	}

	// WorldMap bidirectional neighbors, deterministic RoutesFrom, non-nil VisibleFrom.
	wm := NewWorldMap()
	wm.Places["a"] = PlaceNode{ID: "a", Name: "A", Connections: []markdown.Connection{{To: "b", Ways: []markdown.Way{{By: "walk", Minutes: 5}}}}}
	wm.Places["b"] = PlaceNode{ID: "b", Name: "B"}
	wm.Places["c"] = PlaceNode{ID: "c", Name: "C"}
	if vis := wm.VisibleFrom("b"); len(vis) != 1 || vis[0] != "a" {
		t.Fatalf("expected bidirectional edge b->a, got %+v", vis)
	}
	if vis := wm.VisibleFrom("c"); vis == nil || len(vis) != 0 {
		t.Fatalf("expected non-nil empty VisibleFrom, got %#v", vis)
	}
	if named := PlacesNamedIn(wm, ""); named == nil || len(named) != 0 {
		t.Fatalf("expected non-nil empty PlacesNamedIn, got %#v", named)
	}
}

func TestWave9MapParseEditPagesAndWorldParity(t *testing.T) {
	// ParsePlace rejects NaN entry_minutes and drops map coord when plane is empty string.
	if _, err := ParsePlace("---\nplace_id: a\nname: A\nentry_minutes: .nan\n---\nBody\n"); err == nil {
		t.Fatal("expected ParsePlace to reject NaN entry_minutes")
	}
	p, err := ParsePlace("---\nplace_id: a\nname: A\nmap: { plane: \"\", x: 1, y: 2 }\n---\n## Section\nHidden\n")
	if err != nil {
		t.Fatal(err)
	}
	if p.Map != nil {
		t.Fatalf("expected invalid empty plane to drop map coord, got %+v", p.Map)
	}
	if got := openingOf(p.BodyMarkdown); got != "" {
		t.Fatalf("expected leading ## section to produce empty opening, got %q", got)
	}

	// firstSentenceText flattens whitespace and uses .+?.
	if got := firstSentenceText("Hello\nworld. More."); got != "Hello world." {
		t.Fatalf("unexpected firstSentenceText: %q", got)
	}
	if got := firstSentenceText(". foo."); got != ". foo." {
		t.Fatalf("expected .+? to skip leading dot, got %q", got)
	}

	// ApplyPlaceEdit blocks path traversal IDs.
	dir := t.TempDir()
	_, err = ApplyPlaceEdit(dir, nil, PlaceEditSpec{
		Create: []PlaceCreateSpec{{ID: "../../evil", Name: "Evil", X: 1, Y: 2}},
	}, dir)
	if err == nil {
		t.Fatal("expected path traversal create id rejected")
	}

	// fmtFloat preserves >6 significant digits without %g truncation.
	if got := fmtFloat(1234567.5); got != "1234567.5" {
		t.Fatalf("expected full precision float, got %q", got)
	}

	// WithoutPlace preserves orphaned home when parent=="" and strips 2-space block connections.
	src := "---\nplace_id: x\nhome: gone\nconnections:\n  - to: gone\n    ways:\n      - { by: walk, minutes: 5 }\n---\n\n# X\n"
	out := WithoutPlace(src, "gone", "")
	if !strings.Contains(out, "home: gone") {
		t.Fatalf("expected orphaned home preserved, got:\n%s", out)
	}
	if strings.Contains(out, "to: gone") || strings.Contains(out, "ways:") {
		t.Fatalf("expected 2-space connection block removed, got:\n%s", out)
	}
	if !strings.Contains(out, "connections: []") {
		t.Fatalf("expected empty connections converted to [], got:\n%s", out)
	}

	// RenameCards does not interpret $ in place name.
	ws := t.TempDir()
	cardDir := filepath.Join(ws, "wiki", "concepts")
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	card := filepath.Join(cardDir, "shop.md")
	if err := os.WriteFile(card, []byte("---\nname: Old\nplace_id: shop\n---\n\n# Old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	RenameCards([]string{ws}, "shop", "$5 ${1} Shop", ws)
	raw, _ := os.ReadFile(card)
	if !strings.Contains(string(raw), "$5 ${1} Shop") {
		t.Fatalf("expected literal $ preserved in RenameCards, got:\n%s", string(raw))
	}

	// RenderWhereabouts respects limit=0, personLabel, and includes YYYY-MM-DD in clock.
	wm := BuildMap([]Place{
		{ID: "cafe", Name: "Cafe", EntryMinutes: 1, Summary: "Warm."},
		{ID: "park", Name: "Park", EntryMinutes: 2, Summary: "Green."},
	}, nil)
	rec := LocationRecord{PlaceID: "cafe", Since: 1_796_140_800_000}
	txt := RenderWhereabouts(wm, &rec, 1_796_140_800_000, PlaceKnowledge{Known: map[string]bool{"cafe": true, "park": true}}, 0, []Companion{{ID: "alice", Name: "alice"}}, "", nil)
	if !strings.Contains(txt, "`alice`") || strings.Contains(txt, "alice `alice`") {
		t.Fatalf("expected personLabel without duplicate name, got:\n%s", txt)
	}
	if strings.Contains(txt, "Park `park`") {
		t.Fatalf("expected limit=0 to exclude known places list, got:\n%s", txt)
	}
	if s := formatSimClock(1_796_140_800_000); !strings.Contains(s, "2026-12-01") {
		t.Fatalf("expected YYYY-MM-DD in formatSimClock, got %q", s)
	}

	// LintMap returns non-nil empty slice when wiki has no places.
	if findings := LintMap(t.TempDir()); findings == nil || len(findings) != 0 {
		t.Fatalf("expected non-nil empty LintMap slice, got %#v", findings)
	}
}

func TestWave9WithoutGroupsASTTakenNamesAndOptionalString(t *testing.T) {
	// withoutGroups handles string, list, and map forms, deletes empty fields, and preserves `everyone`.
	docStr := "---\nname: Test\nknown: club, everyone, other\nin:\n  - club\n  - keep\n---\nBody with [[club]].\n"
	got := WithoutLinks(docStr, "club", "Club Room", []string{"everyone"})
	if strings.Contains(got, "club") {
		t.Fatalf("expected club removed from known/in/body, got:\n%s", got)
	}
	if !strings.Contains(got, "everyone") || !strings.Contains(got, "other") || !strings.Contains(got, "keep") {
		t.Fatalf("expected everyone/other/keep preserved, got:\n%s", got)
	}
	onlyGroup := "---\nin: club\n---\nBody.\n"
	gotEmpty := WithoutLinks(onlyGroup, "club", "Club", nil)
	if strings.Contains(gotEmpty, "---") {
		t.Fatalf("expected empty frontmatter removed completely instead of bare ---, got:\n%q", gotEmpty)
	}

	// takenNames preserves alias links when another page still uses that alias.
	wiki := t.TempDir()
	placesDir := filepath.Join(wiki, "entities", "places")
	_ = os.MkdirAll(placesDir, 0o755)
	_ = os.WriteFile(filepath.Join(placesDir, "old_club.md"), []byte("---\nname: Old Club\nplace_id: old_club\naliases:\n  - Hangout\n  - Secret Spot\n---\n\n# Old Club\n"), 0o644)
	_ = os.WriteFile(filepath.Join(placesDir, "new_club.md"), []byte("---\nname: New Club\nplace_id: new_club\naliases:\n  - Hangout\n---\n\n# New Club\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wiki, "notes.md"), []byte("---\nname: Notes\n---\nSee [[Hangout]] and [[Secret Spot]].\n"), 0o644)
	if _, _, err := RemovePlacePages(wiki, nil, "old_club", "", wiki, nil); err != nil {
		t.Fatalf("RemovePlacePages failed: %v", err)
	}
	notesRaw, _ := os.ReadFile(filepath.Join(wiki, "notes.md"))
	notes := string(notesRaw)
	if !strings.Contains(notes, "[[Hangout]]") {
		t.Fatalf("expected [[Hangout]] preserved because new_club uses alias, got:\n%s", notes)
	}
	if strings.Contains(notes, "[[Secret Spot]]") {
		t.Fatalf("expected [[Secret Spot]] unlinked, got:\n%s", notes)
	}

	// OptionalString distinguishes omitted vs explicit null vs string in JSON.
	var omitted, nulled, valued PlaceUpdateSpec
	if err := json.Unmarshal([]byte(`{"name":"X"}`), &omitted); err != nil {
		t.Fatal(err)
	}
	if omitted.Parent.Set {
		t.Fatalf("expected omitted parent Set=false, got %+v", omitted.Parent)
	}
	if err := json.Unmarshal([]byte(`{"parent":null,"map":{"x":1,"y":2,"plane":null}}`), &nulled); err != nil {
		t.Fatal(err)
	}
	if !nulled.Parent.Set || nulled.Parent.Value != nil {
		t.Fatalf("expected explicit null parent, got %+v", nulled.Parent)
	}
	if nulled.Map == nil || !nulled.Map.Plane.Set || nulled.Map.Plane.Value != nil {
		t.Fatalf("expected explicit null plane, got %+v", nulled.Map)
	}
	if err := json.Unmarshal([]byte(`{"parent":"school","map":{"x":3,"y":4,"plane":"upper"}}`), &valued); err != nil {
		t.Fatal(err)
	}
	if !valued.Parent.Set || valued.Parent.Value == nil || *valued.Parent.Value != "school" {
		t.Fatalf("expected parent=school, got %+v", valued.Parent)
	}

	// WithPositionStrict keeps plane when omitted, removes when null.
	pageWithPlane := "---\nname: Hall\nplace_id: hall\nmap: { plane: upper, x: 1, y: 2 }\n---\n\n# Hall\n"
	keptPlane, err := WithPositionStrict(pageWithPlane, 5, 6, OptionalString{})
	if err != nil || !strings.Contains(keptPlane, "plane: upper") {
		t.Fatalf("expected plane kept when omitted, got %q err=%v", keptPlane, err)
	}
	clearedPlane, err := WithPositionStrict(pageWithPlane, 5, 6, NullString())
	if err != nil || strings.Contains(clearedPlane, "plane:") {
		t.Fatalf("expected plane removed on explicit null, got %q err=%v", clearedPlane, err)
	}

	// PlaceCreateSpec.EntryMinutes preserves explicit 0 instead of defaulting to 1.
	zero := 0.0
	zeroPage := newPlaceText(PlaceCreateSpec{ID: "gate", Name: "Gate", EntryMinutes: &zero, X: 0, Y: 0})
	if !strings.Contains(zeroPage, "entry_minutes: 0\n") {
		t.Fatalf("expected entry_minutes: 0 preserved, got:\n%s", zeroPage)
	}
	defaultPage := newPlaceText(PlaceCreateSpec{ID: "gate2", Name: "Gate 2", X: 0, Y: 0})
	if !strings.Contains(defaultPage, "entry_minutes: 1\n") {
		t.Fatalf("expected nil EntryMinutes to default to 1, got:\n%s", defaultPage)
	}
}
