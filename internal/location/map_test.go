package location

import "testing"

func TestRouteBetweenAndPositionAt(t *testing.T) {
	wm := NewWorldMap()
	wm.AddPlace(PlaceNode{
		ID:           "dorm",
		Name:         "Dorm",
		EntryMinutes: 2,
		Parent:       "campus",
	})
	wm.AddPlace(PlaceNode{
		ID:           "campus",
		Name:         "Campus",
		EntryMinutes: 0,
	})
	wm.AddPlace(PlaceNode{
		ID:           "cafe",
		Name:         "Cafe",
		EntryMinutes: 3,
		Parent:       "campus",
	})

	trip, ok := wm.RouteBetween("dorm", "cafe", 1_000_000)
	if !ok {
		t.Fatal("expected route from dorm to cafe")
	}
	if trip.UsualMinutes != 5 {
		t.Fatalf("expected 5 minutes, got %v", trip.UsualMinutes)
	}
	if len(trip.Legs) != 3 {
		t.Fatalf("expected 3 legs, got %d", len(trip.Legs))
	}

	rec := LocationRecord{PlaceID: "dorm", Since: 0, Trip: &trip}
	posMid := PositionAt(rec, 1_000_000+2*60_000)
	if posMid.Kind != "traveling" || posMid.Near != "campus" {
		t.Fatalf("expected traveling near campus, got %+v", posMid)
	}
	posEnd := PositionAt(rec, 1_000_000+5*60_000)
	if posEnd.Kind != "at" || posEnd.PlaceID != "cafe" {
		t.Fatalf("expected at cafe, got %+v", posEnd)
	}
}
