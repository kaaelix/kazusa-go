package timeline

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTimelineHTTP(t *testing.T) {
	mux := http.NewServeMux()
	RegisterHTTP(mux, func(*http.Request) bool { return false }, Sources{
		OwnerID: "user:sensei",
		Messages: func(QueryWindow) []JournalEvent {
			return []JournalEvent{
				{SimTime: 200, Kind: "message.sent", Actors: []string{"alice", "bob"}, Payload: map[string]any{"messageId": "m1"}},
				{SimTime: 300, Kind: "message.sent", Actors: []string{"user:sensei", "alice"}, Payload: map[string]any{"messageId": "m2"}},
			}
		},
		Decisions: func(QueryWindow) []JournalEvent {
			return []JournalEvent{
				{SimTime: 250, Kind: "attention.decided", Actors: []string{"alice"}},
			}
		},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/timeline?limit=2", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp TimelineResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Events) != 2 || resp.Events[0].Kind != "attention.decided" || resp.Events[1].Kind != "message.sent" {
		t.Fatalf("expected owner event excluded and sorted newest-first, got %+v", resp)
	}

	// Empty timeline must serialize "events":[] (never null) for @kazusa/client Zod.
	emptyMux := http.NewServeMux()
	RegisterHTTP(emptyMux, func(*http.Request) bool { return true }, Sources{})
	erec := httptest.NewRecorder()
	emptyMux.ServeHTTP(erec, httptest.NewRequest("GET", "/kazusa/timeline", nil))
	if !strings.Contains(erec.Body.String(), `"events":[]`) {
		t.Fatalf("expected empty events array [], got %s", erec.Body.String())
	}

	// Historical nil array fields in memory.consolidated / attention.decided payloads must serialize as [] (never null).
	normMux := http.NewServeMux()
	RegisterHTTP(normMux, func(*http.Request) bool { return true }, Sources{
		Ledger: func(QueryWindow) []JournalEvent {
			return []JournalEvent{
				{
					SimTime: 400,
					Kind:    "memory.consolidated",
					Actors:  []string{"arona"},
					Payload: map[string]any{"runId": "r1", "from": 100, "to": 400, "pages": nil, "newPages": nil, "notes": 1},
				},
			}
		},
	})
	nrec := httptest.NewRecorder()
	normMux.ServeHTTP(nrec, httptest.NewRequest("GET", "/kazusa/timeline", nil))
	body := nrec.Body.String()
	if !strings.Contains(body, `"pages":[]`) || !strings.Contains(body, `"newPages":[]`) {
		t.Fatalf("expected normalized empty arrays in memory.consolidated, got %s", body)
	}

	// Legacy location.noticed rows (`place`/`kind`/`others`) must normalize to @kazusa/client LocationNoticedEventSchema.
	locMux := http.NewServeMux()
	RegisterHTTP(locMux, func(*http.Request) bool { return true }, Sources{
		Ledger: func(QueryWindow) []JournalEvent {
			return []JournalEvent{
				{
					SimTime: 500,
					Kind:    "location.noticed",
					Actors:  []string{"asuna-ichinose"},
					Payload: map[string]any{"place": "schale_cafe", "kind": "comes", "others": []any{"sof"}},
				},
			}
		},
	})
	lrec := httptest.NewRecorder()
	locMux.ServeHTTP(lrec, httptest.NewRequest("GET", "/kazusa/timeline", nil))
	var locResp TimelineResponse
	if err := json.Unmarshal(lrec.Body.Bytes(), &locResp); err != nil || len(locResp.Events) != 1 {
		t.Fatalf("expected 1 normalized location.noticed event, got err=%v body=%s", err, lrec.Body.String())
	}
	lp := locResp.Events[0].Payload
	if lp["placeId"] != "schale_cafe" || lp["moment"] != "comes" || locResp.Events[0].PlaceID != "schale_cafe" {
		t.Fatalf("unexpected location.noticed normalization: %+v", locResp.Events[0])
	}
	if _, hasLegacy := lp["place"]; hasLegacy {
		t.Fatalf("legacy key 'place' should be stripped, got %+v", lp)
	}
}
