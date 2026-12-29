package location_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/location"
)

func TestLocationConfigValidate(t *testing.T) {
	cfg := location.DefaultLocationConfig("/wiki")
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	bad := cfg
	bad.ListLimit = 99
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for listLimit=99")
	}
}

func TestReadPlaceCardsAndWarn(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "wiki", "concepts")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "cafe.md"), []byte("---\nplace_id: cafe-1\naliases: [Shop]\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "broken.md"), []byte("---\nplace_id: [unclosed\n---\n"), 0o644)

	var warnings []string
	cards := location.ReadPlaceCards(tmp, func(m string) { warnings = append(warnings, m) })
	if len(cards) != 1 || cards[0].PlaceID != "cafe-1" {
		t.Fatalf("unexpected cards: %+v", cards)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning for broken yaml, got %v", warnings)
	}
}

func TestLocationHTTP(t *testing.T) {
	wm := location.NewWorldMap()
	wm.AddPlace(location.PlaceNode{ID: "cafe", Name: "After-School Cafe", Aliases: []string{"cafe"}})
	records := map[string]location.LocationRecord{
		"kazusa": {PlaceID: "cafe", Since: 100, Noticed: []string{"yoshimi"}},
	}

	mux := http.NewServeMux()
	location.RegisterLocationHTTP(mux, location.LocationHTTPDeps{
		WorldMap:     func() *location.WorldMap { return wm },
		BackdropOf:   func(_ *location.WorldMap, id string) string { return id + ".webp" },
		Participants: func() []string { return []string{"kazusa"} },
		Record:       func(id string) (location.LocationRecord, bool) { r, ok := records[id]; return r, ok },
		PlayingActorID: func(r *http.Request) (string, bool) {
			if r.Header.Get("X-Play") == "1" {
				return "kazusa", true
			}
			return "", false
		},
		PlaceActor: func(actorID, placeID string) (location.LocationRecord, error) {
			rec := location.LocationRecord{PlaceID: placeID, Since: 200}
			records[actorID] = rec
			return rec, nil
		},
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/places", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"After-School Cafe"`) {
		t.Fatalf("places failed: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/locations", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kazusa"`) {
		t.Fatalf("locations failed: %d %s", rec.Code, rec.Body.String())
	}

	// Watching cannot move
	mv, _ := json.Marshal(map[string]string{"placeId": "cafe"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/move", bytes.NewReader(mv)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 while watching, got %d", rec.Code)
	}

	// Playing moves
	req := httptest.NewRequest("POST", "/kazusa/move", bytes.NewReader(mv))
	req.Header.Set("X-Play", "1")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"since":200`) {
		t.Fatalf("move failed: %d %s", rec.Code, rec.Body.String())
	}
}
