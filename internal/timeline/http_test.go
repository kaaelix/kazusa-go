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
}
