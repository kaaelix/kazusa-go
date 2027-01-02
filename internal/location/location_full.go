package location

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

// Arrival mirrors `Arrival` in kazusa-ref `location/location.ts`.
type Arrival struct {
	Record LocationRecord
	Note   string
}

// PlannedMove mirrors `PlannedMove` in kazusa-ref `location/location.ts`.
type PlannedMove struct {
	Record  *LocationRecord
	Note    string
	Payload map[string]any
}

// ActiveTaskInput carries task fields needed by `PlanStart` / `PlanDelay`.
type ActiveTaskInput struct {
	ID          string
	Type        string
	Description string
	EndAtMS     int64
}

// Companion describes someone standing at the same place.
type Companion struct {
	ID       string
	Name     string
	Activity string
	Doing    string
	Huddle   string
}

// PlaceKnowledge mirrors `PlaceKnowledge` in kazusa-ref `location/location.ts`.
type PlaceKnowledge struct {
	Known       map[string]bool
	Named       []string
	Familiarity map[string]float64
	Home        string
}

// Relocation mirrors `Relocation` in kazusa-ref `location/location.ts`.
type Relocation struct {
	Kind    string // "updated" | "moved"
	Record  *LocationRecord
	PlaceID string
}

func formatSimClock(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("Mon 2006-01-02 15:04")
}

// Arrive mirrors `arrive` in kazusa-ref `location/location.ts`.
func Arrive(wm *FullWorldMap, rec LocationRecord, at int64) (Arrival, bool) {
	if rec.Trip == nil || at < rec.Trip.ArriveAt {
		return Arrival{}, false
	}
	settled := LocationRecord{PlaceID: rec.Trip.To, Since: rec.Trip.ArriveAt}
	if rec.Trip.Purpose != nil {
		return Arrival{Record: settled}, true
	}
	return Arrival{
		Record: settled,
		Note:   fmt.Sprintf("You've arrived at %s.", wm.PlaceLabelFull(rec.Trip.To)),
	}, true
}

func standingAt(rec LocationRecord, at int64) LocationRecord {
	pos := PositionAt(rec, at)
	if pos.Kind == "traveling" {
		return LocationRecord{PlaceID: pos.Near, Since: at}
	}
	return LocationRecord{PlaceID: pos.PlaceID, Since: pos.Since}
}

func makeTripTo(wm *FullWorldMap, taskID, from, to string, departAt int64, arriveAt *int64) (Trip, error) {
	route, err := wm.RouteBetweenFull(from, to)
	if err != nil {
		return Trip{}, err
	}
	arr := departAt + int64(math.Round(route.Minutes*60_000))
	if arriveAt != nil {
		arr = *arriveAt
	}
	span := arr - departAt
	elapsed := 0.0
	legs := []Leg{{PlaceID: from, At: departAt}}
	for i, leg := range route.Legs {
		elapsed += leg.Ways[0].Minutes
		legAt := arr
		if i < len(route.Legs)-1 && route.Minutes > 0 {
			legAt = departAt + int64(math.Round((float64(span)*elapsed)/route.Minutes))
		}
		legs = append(legs, Leg{PlaceID: leg.PlaceID, At: legAt})
	}
	return Trip{
		TaskID:       taskID,
		To:           to,
		DepartAt:     departAt,
		ArriveAt:     arr,
		Legs:         legs,
		UsualMinutes: route.Minutes,
	}, nil
}

// PlanStart mirrors `planStart` in kazusa-ref `location/location.ts`.
func PlanStart(wm *FullWorldMap, rec *LocationRecord, at int64, task ActiveTaskInput, where string, travel bool) (PlannedMove, error) {
	target, found := wm.ResolvePlaceFull(where)
	var here *LocationRecord
	if rec != nil {
		s := standingAt(*rec, at)
		here = &s
	}
	nameOf := func(id string) string {
		if p, ok := wm.Places[id]; ok && p.Name != "" {
			return p.Name
		}
		return id
	}
	if !found {
		spot := strings.TrimSpace(where)
		if here == nil {
			return PlannedMove{Note: fmt.Sprintf("At %s.", spot), Payload: map[string]any{"spot": spot}}, nil
		}
		if travel {
			return PlannedMove{
				Record: here,
				Note:   fmt.Sprintf("You don't know the way to %q: it isn't anywhere you know how to get to. You're still at %s.", spot, nameOf(here.PlaceID)),
				Payload: map[string]any{
					"where":   here.PlaceID,
					"unknown": spot,
				},
			}, nil
		}
		return PlannedMove{
			Record: here,
			Note:   fmt.Sprintf("At %s, in %s: somewhere only you have noticed so far.", spot, nameOf(here.PlaceID)),
			Payload: map[string]any{
				"where": here.PlaceID,
				"spot":  spot,
			},
		}, nil
	}
	if here != nil && here.PlaceID != target.ID {
		routes := wm.RoutesFromFull(here.PlaceID)
		route, ok := routes[target.ID]
		if !ok {
			return PlannedMove{}, fmt.Errorf("There's no way you know of from %s to %s.", nameOf(here.PlaceID), target.Name)
		}
		if !travel && at+int64(route.Minutes*60_000) >= task.EndAtMS {
			return PlannedMove{}, fmt.Errorf(
				"Getting from %s to %s usually takes %s, which doesn't fit in this %d-minute activity.",
				nameOf(here.PlaceID), target.Name, DescribeTravelRoute(route), int(math.Round(float64(task.EndAtMS-at)/60_000)),
			)
		}
	}
	payload := map[string]any{"where": target.ID}
	if here == nil {
		settled := LocationRecord{PlaceID: target.ID, Since: at}
		return PlannedMove{Record: &settled, Note: fmt.Sprintf("At %s.", nameOf(target.ID)), Payload: payload}, nil
	}
	if target.ID == here.PlaceID {
		word := "At"
		if travel {
			word = "Around"
		}
		return PlannedMove{Record: here, Note: fmt.Sprintf("%s %s.", word, nameOf(target.ID)), Payload: payload}, nil
	}
	var arrivePtr *int64
	if travel {
		arrivePtr = &task.EndAtMS
	}
	trip, err := makeTripTo(wm, task.ID, here.PlaceID, target.ID, at, arrivePtr)
	if err != nil {
		return PlannedMove{}, err
	}
	if !travel {
		trip.Purpose = &TripPurpose{
			Description: task.Description,
			Minutes:     int(math.Round(float64(task.EndAtMS-trip.ArriveAt) / 60_000)),
		}
	}
	route, _ := wm.RouteBetweenFull(here.PlaceID, target.ID)
	usual := DescribeTravelRoute(route)
	note := fmt.Sprintf("You walk over from %s first (usually %s), arriving %s.", nameOf(here.PlaceID), usual, formatSimClock(trip.ArriveAt))
	if travel {
		note = fmt.Sprintf("Traveling from %s to %s (usually %s); arriving %s.", nameOf(here.PlaceID), nameOf(target.ID), usual, formatSimClock(trip.ArriveAt))
	}
	next := *here
	next.Trip = &trip
	payload["from"] = here.PlaceID
	payload["arriveAt"] = trip.ArriveAt
	payload["usualMinutes"] = trip.UsualMinutes
	return PlannedMove{Record: &next, Note: note, Payload: payload}, nil
}

// PlanDelay mirrors `planDelay` in kazusa-ref `location/location.ts`.
func PlanDelay(wm *FullWorldMap, rec *LocationRecord, at int64, task ActiveTaskInput) PlannedMove {
	if rec == nil || rec.Trip == nil || rec.Trip.Purpose != nil || rec.Trip.TaskID != task.ID || at >= rec.Trip.ArriveAt {
		return PlannedMove{}
	}
	trip := *rec.Trip
	arriveAt := task.EndAtMS
	stretch := float64(arriveAt-at) / float64(trip.ArriveAt-at)
	legs := make([]Leg, len(trip.Legs))
	for i, leg := range trip.Legs {
		if i == len(trip.Legs)-1 {
			legs[i] = Leg{PlaceID: leg.PlaceID, At: arriveAt}
		} else if leg.At <= at {
			legs[i] = leg
		} else {
			legs[i] = Leg{PlaceID: leg.PlaceID, At: at + int64(math.Round(float64(leg.At-at)*stretch))}
		}
	}
	trip.ArriveAt = arriveAt
	trip.Legs = legs
	next := *rec
	next.Trip = &trip
	name := trip.To
	if p, ok := wm.Places[trip.To]; ok && p.Name != "" {
		name = p.Name
	}
	return PlannedMove{
		Record:  &next,
		Note:    fmt.Sprintf("Still on the way; arriving at %s %s.", name, formatSimClock(arriveAt)),
		Payload: map[string]any{"arriveAt": arriveAt},
	}
}

// RenderWhereabouts mirrors `renderWhereabouts` in kazusa-ref `location/location.ts`.
func RenderWhereabouts(
	wm *FullWorldMap,
	rec *LocationRecord,
	at int64,
	knowledge PlaceKnowledge,
	limit int,
	company []Companion,
	ownHuddle string,
	exclude map[string]bool,
) string {
	if rec == nil {
		return "You haven't settled anywhere yet."
	}
	nameOf := func(id string) string {
		if p, ok := wm.Places[id]; ok && p.Name != "" {
			return p.Name
		}
		return id
	}
	pos := PositionAt(*rec, at)
	if pos.Kind == "traveling" {
		return fmt.Sprintf("On your way from %s to %s `%s`; near %s `%s` now. Arriving %s.",
			nameOf(pos.From), nameOf(pos.Trip.To), pos.Trip.To, nameOf(pos.Near), pos.Near, formatSimClock(pos.Trip.ArriveAt))
	}
	place, ok := wm.Places[pos.PlaceID]
	if !ok {
		return fmt.Sprintf("Somewhere unknown (%s).", pos.PlaceID)
	}
	around := wm.VisibleFromFull(place.ID)
	aroundSet := map[string]bool{}
	for _, id := range around {
		aroundSet[id] = true
	}
	routes := wm.RoutesFromFull(place.ID)
	fam := func(id string) float64 {
		if v, ok := knowledge.Familiarity[id]; ok {
			return v
		}
		return math.Inf(-1)
	}
	var familiar []string
	for id := range knowledge.Known {
		familiar = append(familiar, id)
	}
	sort.Slice(familiar, func(i, j int) bool {
		fi, fj := fam(familiar[i]), fam(familiar[j])
		if fi != fj {
			return fi > fj
		}
		di, okI := routes[familiar[i]]
		dj, okJ := routes[familiar[j]]
		mi, mj := math.Inf(1), math.Inf(1)
		if okI {
			mi = di.Minutes
		}
		if okJ {
			mj = dj.Minutes
		}
		if mi != mj {
			return mi < mj
		}
		return familiar[i] < familiar[j]
	})
	var candidates []string
	seen := map[string]bool{}
	addCand := func(id string) {
		if id == "" || id == place.ID || aroundSet[id] || (exclude != nil && exclude[id]) || seen[id] {
			return
		}
		if _, reachable := routes[id]; !reachable {
			return
		}
		seen[id] = true
		candidates = append(candidates, id)
	}
	addCand(knowledge.Home)
	for _, id := range knowledge.Named {
		addCand(id)
	}
	for _, id := range familiar {
		addCand(id)
	}
	if limit >= 0 && len(candidates) > limit {
		candidates = candidates[:limit]
	}
	plain := func(s string) string {
		return markdown.PlainLinks(s, func(id string) string {
			if wm.Names != nil {
				if n, ok := wm.Names[id]; ok {
					return n
				}
			}
			return id
		})
	}
	head := wm.PlaceLabelFull(place.ID) + "."
	if place.Summary != "" {
		head += " " + plain(place.Summary)
	}
	lines := []string{head}
	desc := strings.TrimSpace(plain(openingOf(place.BodyMarkdown)))
	if !knowledge.Known[place.ID] && desc != "" {
		lines = append(lines, "New to you; you take it all in: "+desc)
	}
	if len(company) == 0 {
		lines = append(lines, "With you: no one you've noticed.")
	} else {
		items := make([]string, len(company))
		for i, c := range company {
			var notes []string
			if c.Activity != "" {
				if c.Doing != "" {
					notes = append(notes, c.Activity+": "+c.Doing)
				} else {
					notes = append(notes, c.Activity)
				}
			}
			if c.Huddle != "" {
				if c.Huddle == ownHuddle {
					notes = append(notes, "talking with you")
				} else {
					notes = append(notes, "talking")
				}
			}
			label := "`" + c.ID + "`"
			if c.Name != "" && c.Name != c.ID {
				label = c.Name + " `" + c.ID + "`"
			}
			if len(notes) > 0 {
				label += fmt.Sprintf(" (%s)", strings.Join(notes, "; "))
			}
			items[i] = label
		}
		lines = append(lines, "With you: "+strings.Join(items, "; "))
	}
	if len(around) > 0 {
		lines = append(lines, "Around you: "+wm.RenderTravelTimes(place.ID, around, limit))
	}
	if len(candidates) > 0 {
		lines = append(lines, "Places you know: "+wm.RenderTravelTimes(place.ID, candidates, -1))
	}
	return strings.Join(lines, "\n")
}

// Landing mirrors `landing` in kazusa-ref `location/location.ts`.
func Landing(id string, before, after *FullWorldMap, renames map[string]string, home string) string {
	carry := func(s string) string {
		if n, ok := renames[s]; ok {
			return n
		}
		return s
	}
	for cur := id; cur != ""; {
		c := carry(cur)
		if _, ok := after.Places[c]; ok {
			return c
		}
		if before == nil {
			break
		}
		cur = before.Places[cur].Parent
	}
	if home != "" {
		if _, ok := after.Places[home]; ok {
			return home
		}
	}
	if len(after.Order) > 0 {
		return after.Order[0]
	}
	return ""
}

// ComputeRelocation mirrors `relocation` in kazusa-ref `location/location.ts`.
func ComputeRelocation(rec LocationRecord, at int64, before, after *FullWorldMap, renames map[string]string, home string) *Relocation {
	has := func(id string) bool { _, ok := after.Places[id]; return ok }
	carry := func(id string) string {
		if has(id) {
			return id
		}
		if n, ok := renames[id]; ok {
			return n
		}
		return id
	}
	legs := make([]Leg, 0)
	if rec.Trip != nil {
		for _, l := range rec.Trip.Legs {
			lid := carry(l.PlaceID)
			if l.At > at || has(lid) {
				legs = append(legs, Leg{PlaceID: lid, At: l.At})
			}
		}
	}
	travelling := rec.Trip != nil && at >= rec.Trip.DepartAt && at < rec.Trip.ArriveAt
	origin := carry(rec.PlaceID)
	if travelling && !has(origin) && len(legs) > 0 {
		origin = legs[0].PlaceID
	}
	carried := ClientRecord(rec)
	carried.PlaceID = origin
	if carried.Trip != nil {
		carried.Trip.To = carry(carried.Trip.To)
		carried.Trip.Legs = legs
	}
	pos := PositionAt(carried, at)
	var needed []string
	if pos.Kind == "at" {
		needed = []string{pos.PlaceID}
	} else {
		needed = []string{pos.Trip.To, pos.Near}
		for _, l := range pos.Trip.Legs {
			if l.At > at {
				needed = append(needed, l.PlaceID)
			}
		}
	}
	allPresent := true
	for _, id := range needed {
		if !has(id) {
			allPresent = false
			break
		}
	}
	if allPresent {
		b1, _ := json.Marshal(carried)
		b2, _ := json.Marshal(rec)
		if string(b1) == string(b2) {
			return nil
		}
		return &Relocation{Kind: "updated", Record: &carried}
	}
	target := pos.PlaceID
	if pos.Kind == "traveling" {
		target = pos.Near
	}
	return &Relocation{
		Kind:    "moved",
		PlaceID: Landing(target, before, after, renames, home),
	}
}
