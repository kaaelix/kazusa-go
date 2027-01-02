package location

import "math"

type Crossing struct {
	Observer string `json:"observer"`
	Subject  string `json:"subject"`
	PlaceID  string `json:"placeId"`
	At       int64  `json:"at"`
	Between  string `json:"between,omitempty"`
}

type stretch struct {
	from Leg
	to   Leg
}

func passes(rec LocationRecord, now int64) []Leg {
	if rec.Trip == nil || len(rec.Trip.Legs) <= 2 {
		return nil
	}
	var out []Leg
	for _, leg := range rec.Trip.Legs[1 : len(rec.Trip.Legs)-1] {
		if leg.At > now {
			out = append(out, leg)
		}
	}
	return out
}

func stretches(rec LocationRecord, now int64) []stretch {
	if rec.Trip == nil || len(rec.Trip.Legs) < 2 {
		return nil
	}
	var out []stretch
	for i := 1; i < len(rec.Trip.Legs); i++ {
		if rec.Trip.Legs[i].At > now {
			out = append(out, stretch{from: rec.Trip.Legs[i-1], to: rec.Trip.Legs[i]})
		}
	}
	return out
}

func meeting(mine, theirs stretch, now int64) (at int64, share float64, ok bool) {
	a := mine.to.At - mine.from.At
	b := theirs.to.At - theirs.from.At
	if a <= 0 || b <= 0 {
		return 0, 0, false
	}
	fa, fb := float64(a), float64(b)
	at = int64(math.Round((fa*fb+float64(mine.from.At)*fb+float64(theirs.from.At)*fa) / (fa + fb)))
	minStart := mine.from.At
	if theirs.from.At > minStart {
		minStart = theirs.from.At
	}
	maxEnd := mine.to.At
	if theirs.to.At < maxEnd {
		maxEnd = theirs.to.At
	}
	if at <= now || at < minStart || at > maxEnd {
		return 0, 0, false
	}
	return at, float64(at-mine.from.At) / float64(a), true
}

func standsAt(rec LocationRecord, placeID string, at int64) bool {
	pos := PositionAt(rec, at)
	return pos.Kind == "at" && pos.PlaceID == placeID
}

type ActorLocation struct {
	ID     string
	Record LocationRecord
}

// Crossings is a 1:1 port of `crossings` in kazusa-ref `location/encounters.ts`.
func Crossings(a, b ActorLocation, now, windowMS int64) []Crossing {
	found := make([]Crossing, 0)
	both := func(placeID string, at int64) {
		found = append(found,
			Crossing{Observer: a.ID, Subject: b.ID, PlaceID: placeID, At: at},
			Crossing{Observer: b.ID, Subject: a.ID, PlaceID: placeID, At: at},
		)
	}

	var meetings []Crossing
	for _, mine := range stretches(a.Record, now) {
		for _, theirs := range stretches(b.Record, now) {
			if mine.from.PlaceID != theirs.to.PlaceID || mine.to.PlaceID != theirs.from.PlaceID {
				continue
			}
			at, share, ok := meeting(mine, theirs, now)
			if !ok {
				continue
			}
			placeID, between := mine.to.PlaceID, mine.from.PlaceID
			if share <= 0.5 {
				placeID, between = mine.from.PlaceID, mine.to.PlaceID
			}
			meetings = append(meetings,
				Crossing{Observer: a.ID, Subject: b.ID, PlaceID: placeID, At: at, Between: between},
				Crossing{Observer: b.ID, Subject: a.ID, PlaceID: placeID, At: at, Between: between},
			)
		}
	}
	found = append(found, meetings...)

	alreadyMet := func(placeID string, at int64) bool {
		for _, m := range meetings {
			diff := m.At - at
			if diff < 0 {
				diff = -diff
			}
			if (m.PlaceID == placeID || m.Between == placeID) && diff <= windowMS {
				return true
			}
		}
		return false
	}

	aPasses := passes(a.Record, now)
	bPasses := passes(b.Record, now)
	for _, p := range aPasses {
		if standsAt(b.Record, p.PlaceID, p.At) {
			both(p.PlaceID, p.At)
		}
	}
	for _, p := range bPasses {
		if standsAt(a.Record, p.PlaceID, p.At) {
			both(p.PlaceID, p.At)
		}
	}
	for _, mine := range aPasses {
		for _, theirs := range bPasses {
			if mine.PlaceID != theirs.PlaceID {
				continue
			}
			diff := mine.At - theirs.At
			if diff < 0 {
				diff = -diff
			}
			at := mine.At
			if theirs.At > at {
				at = theirs.At
			}
			if diff <= windowMS && !alreadyMet(mine.PlaceID, at) {
				both(mine.PlaceID, at)
			}
		}
	}
	return found
}
