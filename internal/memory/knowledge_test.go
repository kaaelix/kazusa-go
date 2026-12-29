package memory

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func testConcept(id, front string, body ...string) markdown.Page {
	b := "Lead."
	if len(body) > 0 {
		b = body[0]
	}
	return markdown.ParsePage("---\n"+front+"\n---\n# "+id+"\n\n"+b+"\n", "concepts/"+id+".md")
}

func testGroup(id, front string, body ...string) markdown.Page {
	return testConcept(id, "group: true\n"+front, body...)
}

func testPlace(id, front string) markdown.Page {
	return testConcept(id, "place_id: "+id+"\n"+front)
}

func testPerson(id, front string, body ...string) markdown.Page {
	b := "Lead."
	if len(body) > 0 {
		b = body[0]
	}
	return markdown.ParsePage("---\n"+front+"\n---\n# "+id+"\n\n"+b+"\n", "characters/"+id+".md")
}

func testOlder(folder, id, front string) markdown.Page {
	return markdown.ParsePage("---\n"+front+"\n---\n# "+id+"\n\nLead.\n", folder+"/"+id+".md")
}

func TestWorldModelDepthParity(t *testing.T) {
	wm := NewWorldModel([]markdown.Page{
		testConcept("kivotos", "known: { everyone: knows }"),
		testGroup("trinity", "known: { everyone: heard of }\naliases: [Trinity General School]"),
		testGroup("gehenna", "known: { everyone: heard of }"),
		testGroup("sweets", "known: { trinity: knows }\naliases: [Sweets Club]"),
		testGroup("prefects", "known: { everyone: heard of, gehenna: knows }"),
		testConcept("rumour", "known: { gehenna: heard of }"),
		testPlace("campus", "known: { trinity: knows }"),
		testPlace("library", "parent: campus\nknown: { trinity: knows }"),
		testPlace("gehenna_hall", "known: { gehenna: knows }"),
		testPlace("west_annex", "parent: campus\nknown: { trinity: knows }"),
		testPlace("clubroom", "parent: west_annex\nknown: { sweets: close, trinity: knows }"),
		testPlace("kazusa_room", "parent: west_annex"),
		testPerson("kazusa", "in: { Sweets Club: close, Trinity General School: knows }\nhome: kazusa_room"),
		testPerson("natsu", "in: { Sweets Club: close, Trinity General School: member }"),
		testPerson("hina", "in: { gehenna: knows }\nhome: campus"),
		testPerson("makoto", "in: { gehenna: close }\nknown: { trinity: heard of }"),
	})

	cases := []struct {
		label, who, what string
		want             Depth
	}{
		{"own club's room", "kazusa", "clubroom", DepthIntimate},
		{"clubmate's card", "kazusa", "natsu", DepthIntimate},
		{"around their home", "kazusa", "west_annex", DepthIntimate},
		{"own school's places", "kazusa", "library", DepthFamiliar},
		{"own school", "kazusa", "trinity", DepthFamiliar},
		{"own club", "kazusa", "sweets", DepthIntimate},
		{"rival's public body", "kazusa", "prefects", DepthHeardOf},
		{"everyone knows", "kazusa", "kivotos", DepthFamiliar},
		{"rival's place", "natsu", "gehenna_hall", DepthNone},
		{"group heard of", "hina", "rumour", DepthHeardOf},
		{"someone group heard of", "kazusa", "makoto", DepthHeardOf},
		{"group only heard of them", "makoto", "library", DepthNone},
		{"own room", "kazusa", "kazusa_room", DepthIntimate},
		{"someone else's room", "natsu", "kazusa_room", DepthNone},
	}
	for _, tc := range cases {
		if got := wm.Depth(tc.who, tc.what, false).Depth; got != tc.want {
			t.Errorf("%s (%s -> %s): got %q, want %q", tc.label, tc.who, tc.what, got, tc.want)
		}
	}

	if wm.Depth("hina", "campus", false).Depth != DepthIntimate || wm.Depth("hina", "library", false).Depth != DepthNone {
		t.Fatalf("living on campus root must not grant library")
	}
	if got := wm.Depth("natsu", "kazusa_room", true); got != (Knowledge{Depth: DepthFamiliar, Why: "they have their own page on it"}) {
		t.Fatalf("unexpected experienced depth: %+v", got)
	}
	if got := wm.Depth("kazusa", "library", false).Why; got != "in trinity" {
		t.Fatalf("expected why='in trinity', got %q", got)
	}
	if got := wm.Depth("kazusa", "clubroom", false).Why; got != "in sweets" {
		t.Fatalf("expected why='in sweets', got %q", got)
	}
	if got := wm.Depth("kazusa", "prefects", false).Why; got != "known to everyone" {
		t.Fatalf("expected why='known to everyone', got %q", got)
	}
	if got := wm.Members("sweets"); !reflect.DeepEqual(got, []string{"kazusa", "natsu"}) {
		t.Fatalf("unexpected sweets members: %v", got)
	}
	fp := wm.Footprint("natsu", nil)
	if !slices.Contains(fp[DepthIntimate], "clubroom") || !slices.Contains(fp[DepthNone], "gehenna_hall") || slices.Contains(fp[DepthNone], "natsu") {
		t.Fatalf("unexpected footprint: %+v", fp)
	}

	// Group cap by involvement.
	school := NewWorldModel([]markdown.Page{
		testGroup("trinity", "known: { everyone: heard of }"),
		testConcept("vault", "known: { trinity: close }"),
		testPerson("hifumi", "in: { trinity: close }"),
		testPerson("koharu", "in: { trinity: knows }"),
		testPerson("mob", "in: { trinity: heard of }"),
	})
	if school.Depth("hifumi", "vault", false).Depth != DepthIntimate ||
		school.Depth("koharu", "vault", false).Depth != DepthFamiliar ||
		school.Depth("mob", "vault", false).Depth != DepthHeardOf {
		t.Fatalf("group involvement cap broken")
	}
	if got := school.Depth("mob", "hifumi", false); got != (Knowledge{Depth: DepthHeardOf, Why: "in trinity", Through: "trinity"}) {
		t.Fatalf("unexpected schoolmate depth: %+v", got)
	}

	// Direct person known & private home protection.
	direct := NewWorldModel([]markdown.Page{
		testConcept("secret_tea", "known: { natsu: close, hifumi: heard of }"),
		testPlace("secret_bench", "known: { hifumi: knows }"),
		testPerson("hifumi", ""),
		testPerson("natsu", "known: { hifumi: knows }"),
	})
	if got := direct.Depth("natsu", "secret_tea", false); got != (Knowledge{Depth: DepthIntimate, Why: "known directly"}) {
		t.Fatalf("unexpected direct depth: %+v", got)
	}
	if got := direct.Depth("hifumi", "natsu", false); got != (Knowledge{Depth: DepthFamiliar, Why: "known directly"}) {
		t.Fatalf("unexpected direct person depth: %+v", got)
	}
	if direct.Depth("natsu", "hifumi", false).Depth != DepthNone {
		t.Fatalf("expected none for natsu -> hifumi")
	}

	homes := NewWorldModel([]markdown.Page{
		testPlace("dorm", ""),
		testPlace("room_natsu", "parent: dorm\nknown: { natsu: close }"),
		testPlace("room_hina", "parent: dorm"),
		testPerson("natsu", "home: room_natsu"),
		testPerson("hina", "home: room_hina"),
	})
	if homes.Depth("hina", "room_natsu", false).Depth != DepthNone {
		t.Fatalf("private home leaked to neighbour via direct known")
	}

	// Legacy world layout.
	older := NewWorldModel([]markdown.Page{
		testOlder("concepts", "kivotos", "renown: famous"),
		testOlder("concepts", "trinity", "groups: [kivotos]"),
		testOlder("concepts", "plot", "known_by: [kazusa]\nrenown: known"),
		testOlder("entities/places", "campus", "groups: [trinity]"),
		testOlder("entities/places", "library", "parent: campus"),
		testOlder("entities/characters", "kazusa", "groups: { trinity: member }"),
		testOlder("entities/characters", "natsu", "groups: { trinity: member }"),
	})
	if older.Upgraded() {
		t.Fatalf("expected older.Upgraded() == false")
	}
	if older.Depth("kazusa", "kivotos", false).Depth != DepthFamiliar ||
		older.Depth("kazusa", "library", false).Depth != DepthFamiliar ||
		older.Depth("kazusa", "plot", false).Depth != DepthIntimate ||
		older.Depth("natsu", "plot", false).Depth != DepthNone {
		t.Fatalf("legacy depth mismatch")
	}

	// Higher level wins when group named twice.
	dupGroup := NewWorldModel([]markdown.Page{
		testGroup("trinity", "aliases: [Trinity]"),
		testPerson("amy", "in: { trinity: knows, Trinity: heard of }"),
	})
	if got := dupGroup.Memberships(dupGroup.Pages["amy"])["trinity"]; got != markdown.LevelKnows {
		t.Fatalf("expected knows, got %q", got)
	}

	// Plain list parses as knows and extracts everyone.
	plain := markdown.ParsePage("---\nknown: [Seminar, everyone]\n---\n# X\n", "concepts/x.md")
	if !reflect.DeepEqual(plain.Frontmatter.Known, []markdown.GroupRef{{Ref: "Seminar", Level: markdown.LevelKnows}}) || plain.Frontmatter.Everyone != markdown.LevelKnows {
		t.Fatalf("unexpected plain known parse: %+v", plain.Frontmatter)
	}

	// Duplicate IDs & collisions.
	dup := NewWorldModel([]markdown.Page{
		markdown.ParsePage("---\nsummary: A group.\n---\n# Manor\n", "concepts/manor.md"),
		markdown.ParsePage("---\nplace_id: manor\nname: Manor\nsummary: A house.\n---\n# Manor\n", "entities/places/manor.md"),
	})
	if len(dup.Duplicates) != 1 {
		t.Fatalf("expected 1 duplicate, got %+v", dup.Duplicates)
	}
	msgs := make([]string, 0)
	for _, f := range LintWorld(dup) {
		msgs = append(msgs, f.Message)
	}
	foundDup := false
	for _, m := range msgs {
		if strings.HasPrefix(m, "two pages share this id") {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("expected duplicate error in lint, got %v", msgs)
	}
}
