package location

import (
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

// ClientRecord mirrors `clientRecord` in kazusa-ref `location/http.ts`.
// Clones nested slices so callers cannot mutate stored records.
func ClientRecord(rec LocationRecord) LocationRecord {
	out := LocationRecord{
		PlaceID: rec.PlaceID,
		Since:   rec.Since,
	}
	if rec.Trip != nil {
		tripCopy := *rec.Trip
		if rec.Trip.Legs != nil {
			tripCopy.Legs = make([]Leg, len(rec.Trip.Legs))
			copy(tripCopy.Legs, rec.Trip.Legs)
		}
		if rec.Trip.Purpose != nil {
			p := *rec.Trip.Purpose
			tripCopy.Purpose = &p
		}
		out.Trip = &tripCopy
	}
	if rec.Noticed != nil {
		out.Noticed = make([]string, len(rec.Noticed))
		copy(out.Noticed, rec.Noticed)
	}
	return out
}

// PlaceEditError mirrors `PlaceEditError` in kazusa-ref `location/map-edit.ts`.
type PlaceEditError struct {
	Status  int
	Message string
}

func (e *PlaceEditError) Error() string { return e.Message }

// WirePlace mirrors each place returned by `GET /kazusa/places`.
type WirePlace struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Aliases      []string              `json:"aliases"`
	Parent       string                `json:"parent,omitempty"`
	Summary      string                `json:"summary"`
	EntryMinutes float64               `json:"entryMinutes"`
	Connections  []markdown.Connection `json:"connections"`
	Map          *markdown.MapCoord    `json:"map,omitempty"`
	Backdrop     string                `json:"backdrop,omitempty"`
	BodyMarkdown string                `json:"bodyMarkdown"`
}

// LocationHTTPDeps injects dependencies matching `location/http.ts`.
type LocationHTTPDeps struct {
	FullPlaces     func() []WirePlace
	WorldMap       func() *WorldMap
	BackdropOf     func(wm *WorldMap, id string) string
	BackdropsWire  func() any
	Times          func() []map[string]any
	EditPlace      func(edit map[string]any) (any, error)
	Participants   func() []string
	Record         func(id string) (LocationRecord, bool)
	PlayingActorID func(r *http.Request) (string, bool)
	PlaceActor     func(actorID, placeID string) (LocationRecord, error)
}

// RegisterLocationHTTP registers `/kazusa/places`, `/kazusa/places/edit`,
// `/kazusa/locations`, and `/kazusa/move` matching `location/http.ts`.
func RegisterLocationHTTP(mux *http.ServeMux, deps LocationHTTPDeps) {
	mux.HandleFunc("GET /kazusa/places", func(w http.ResponseWriter, _ *http.Request) {
		var places []WirePlace
		if deps.FullPlaces != nil {
			places = deps.FullPlaces()
		}
		if places == nil {
			places = []WirePlace{}
		}
		var wm *WorldMap
		if len(places) == 0 && deps.WorldMap != nil {
			wm = deps.WorldMap()
		}
		if wm != nil {
			ids := make([]string, 0, len(wm.Places))
			for id := range wm.Places {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				p := wm.Places[id]
				aliases := make([]string, len(p.Aliases))
				copy(aliases, p.Aliases)
				conns := make([]markdown.Connection, len(p.Connections))
				for i, c := range p.Connections {
					conns[i] = c
					if c.Ways != nil {
						conns[i].Ways = append([]markdown.Way(nil), c.Ways...)
					} else {
						conns[i].Ways = []markdown.Way{}
					}
				}
				wp := WirePlace{
					ID:           p.ID,
					Name:         p.Name,
					Aliases:      aliases,
					Parent:       p.Parent,
					Summary:      p.Summary,
					EntryMinutes: p.EntryMinutes,
					Connections:  conns,
					BodyMarkdown: p.Summary,
				}
				if deps.BackdropOf != nil {
					wp.Backdrop = deps.BackdropOf(wm, id)
				}
				places = append(places, wp)
			}
		}
		var backdrops any = []any{}
		if deps.BackdropsWire != nil {
			if b := deps.BackdropsWire(); b != nil {
				backdrops = b
			}
		}
		var times any = []any{}
		if deps.Times != nil {
			if t := deps.Times(); t != nil {
				times = t
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"places":    places,
			"backdrops": backdrops,
			"times":     times,
		})
	})

	mux.HandleFunc("POST /kazusa/places/edit", func(w http.ResponseWriter, r *http.Request) {
		var edit map[string]any
		if err := httphelper.ReadJSONBody(r, &edit, 2_000_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if deps.EditPlace == nil {
			httphelper.SendJSON(w, http.StatusNotImplemented, map[string]string{"error": "Place editing not configured"})
			return
		}
		res, err := deps.EditPlace(edit)
		if err != nil {
			var pe *PlaceEditError
			if errors.As(err, &pe) {
				httphelper.SendJSON(w, pe.Status, map[string]string{"error": pe.Message})
				return
			}
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("GET /kazusa/locations", func(w http.ResponseWriter, _ *http.Request) {
		records := map[string]LocationRecord{}
		if deps.Participants != nil && deps.Record != nil {
			for _, id := range deps.Participants() {
				if rec, ok := deps.Record(id); ok {
					records[id] = ClientRecord(rec)
				}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"records": records})
	})

	mux.HandleFunc("POST /kazusa/move", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PlaceID string `json:"placeId"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		placeID := strings.TrimSpace(body.PlaceID)
		if placeID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing placeId"})
			return
		}
		actorID := ""
		ok := false
		if deps.PlayingActorID != nil {
			actorID, ok = deps.PlayingActorID(r)
		}
		if !ok || actorID == "" {
			httphelper.SendJSON(w, http.StatusConflict, map[string]string{
				"error": "You're watching. Play as someone to do that.",
			})
			return
		}
		if deps.PlaceActor == nil {
			httphelper.SendJSON(w, http.StatusNotImplemented, map[string]string{"error": "Move not configured"})
			return
		}
		rec, err := deps.PlaceActor(actorID, placeID)
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"record": ClientRecord(rec)})
	})
}
