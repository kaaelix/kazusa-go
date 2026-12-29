package location

import "testing"

func TestCrossingsHeadOn(t *testing.T) {
	a := ActorLocation{
		ID: "a",
		Record: LocationRecord{
			PlaceID: "dorm",
			Trip: &Trip{
				To:       "cafe",
				DepartAt: 0,
				ArriveAt: 1000,
				Legs:     []Leg{{PlaceID: "dorm", At: 0}, {PlaceID: "cafe", At: 1000}},
			},
		},
	}
	b := ActorLocation{
		ID: "b",
		Record: LocationRecord{
			PlaceID: "cafe",
			Trip: &Trip{
				To:       "dorm",
				DepartAt: 0,
				ArriveAt: 1000,
				Legs:     []Leg{{PlaceID: "cafe", At: 0}, {PlaceID: "dorm", At: 1000}},
			},
		},
	}
	found := Crossings(a, b, 0, 60_000)
	if len(found) != 2 || found[0].At != 500 || found[0].Between == "" {
		t.Fatalf("expected head-on crossing at 500ms, got %+v", found)
	}
}
