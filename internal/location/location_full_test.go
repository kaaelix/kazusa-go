package location_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestLocationFullMapAndTravel(t *testing.T) {
	p1, err := location.ParsePlace("---\nplace_id: school\nname: Trinity\nentry_minutes: 1\n---\n\n# Trinity\nA huge campus.\n")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := location.ParsePlace("---\nplace_id: club\nname: Sweets Club\nparent: school\nentry_minutes: 4\n---\n\n# Sweets Club\nWarm tea and cakes.\n")
	if err != nil {
		t.Fatal(err)
	}
	p3 := location.Place{
		ID: "station", Name: "Station", EntryMinutes: 1, Backdrop: "missing_bd",
		Connections: []markdown.Connection{
			{To: "school", Ways: []markdown.Way{{By: "walk", Minutes: 16}, {By: "bike", Minutes: 8}}},
		},
	}
	wm := location.BuildMap([]location.Place{p1, p2, p3}, map[string]bool{"town": true})
	if len(wm.Problems) != 1 || !strings.Contains(wm.Problems[0].Message, "missing_bd") {
		t.Fatalf("expected backdrop warning, got %+v", wm.Problems)
	}
	route, err := wm.RouteBetweenFull("station", "club")
	if err != nil {
		t.Fatal(err)
	}
	desc := location.DescribeTravelRoute(route)
	if !strings.Contains(desc, "20 min on foot") || !strings.Contains(desc, "12 by bike") {
		t.Fatalf("unexpected travel description: %q", desc)
	}
	if got := wm.PlaceLabelFull("club"); !strings.Contains(got, "Trinity") {
		t.Fatalf("unexpected label: %q", got)
	}

	// PlanStart walk-over and renderWhereabouts
	rec := location.LocationRecord{PlaceID: "station", Since: 0}
	mv, err := location.PlanStart(wm, &rec, 0, location.ActiveTaskInput{ID: "t1", Type: "hangout", Description: "cake", EndAtMS: 60 * 60_000}, "club", false)
	if err != nil || mv.Record == nil || mv.Record.Trip == nil || mv.Record.Trip.Purpose == nil {
		t.Fatalf("unexpected planStart: %+v err=%v", mv, err)
	}
	arr, ok := location.Arrive(wm, *mv.Record, mv.Record.Trip.ArriveAt)
	if !ok || arr.Record.PlaceID != "club" || arr.Note != "" {
		t.Fatalf("unexpected arrive for walk-over: %+v ok=%v", arr, ok)
	}
	text := location.RenderWhereabouts(wm, &arr.Record, arr.Record.Since, location.PlaceKnowledge{Known: map[string]bool{}}, 10, nil, "", nil)
	if !strings.Contains(text, "New to you; you take it all in: Warm tea and cakes.") {
		t.Fatalf("unexpected whereabouts:\n%s", text)
	}

	// Relocation when club removed -> falls back to parent school
	wmAfter := location.BuildMap([]location.Place{p1, p3}, nil)
	rel := location.ComputeRelocation(arr.Record, arr.Record.Since, wm, wmAfter, nil, "")
	if rel == nil || rel.Kind != "moved" || rel.PlaceID != "school" {
		t.Fatalf("unexpected relocation: %+v", rel)
	}
}

func TestLocationFullMapEditAndLoadWorld(t *testing.T) {
	tmp := t.TempDir()
	wiki := filepath.Join(tmp, "wiki")
	placesDir := filepath.Join(wiki, "concepts")
	charsDir := filepath.Join(wiki, "characters")
	_ = os.MkdirAll(placesDir, 0o755)
	_ = os.MkdirAll(charsDir, 0o755)
	_ = os.WriteFile(filepath.Join(placesDir, "school.md"), []byte("---\nplace_id: school\nname: School\nentry_minutes: 1\n---\n\n# School\n"), 0o644)
	_ = os.WriteFile(filepath.Join(charsDir, "kazusa.md"), []byte("---\nname: Kazusa\nhome: school\n---\n\n# Kazusa\n"), 0o644)

	loaded, err := location.LoadWorld(wiki, nil)
	if err != nil || loaded == nil || loaded.Homes["kazusa"] != "school" {
		t.Fatalf("loadWorld failed: %+v err=%v", loaded, err)
	}

	newName := "Academy"
	out, err := location.ApplyPlaceEdit(wiki, loaded.Map, location.PlaceEditSpec{
		Create: []location.PlaceCreateSpec{{ID: "cafe", Name: "Cafe", Parent: "school", X: 10, Y: 20}},
		Update: map[string]location.PlaceUpdateSpec{"school": {Name: &newName}},
	}, tmp)
	if err != nil {
		t.Fatalf("applyPlaceEdit failed: %v", err)
	}
	if len(out.Changed) != 2 || len(out.Renamed) != 1 || out.Renamed[0].Name != "Academy" {
		t.Fatalf("unexpected outcome: %+v", out)
	}

	// Rename & remove place pages
	if _, err := location.RenamePlacePages(wiki, nil, "cafe", "bistro", tmp); err != nil {
		t.Fatalf("renamePlacePages failed: %v", err)
	}
	parent, _, err := location.RemovePlacePages(wiki, nil, "bistro", "", tmp, nil)
	if err != nil || parent != "school" {
		t.Fatalf("removePlacePages failed: parent=%q err=%v", parent, err)
	}
}
