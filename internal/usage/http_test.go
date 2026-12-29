package usage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUsageHTTP(t *testing.T) {
	mux := http.NewServeMux()
	RegisterHTTP(mux, func(start, end string) (SessionsUsageResult, error) {
		return SessionsUsageResult{StartDate: start, EndDate: end, SessionCount: 4, CacheStatus: "stale"}, nil
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/usage?days=7", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp UsageResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.SessionCount != 4 || !resp.Partial {
		t.Fatalf("unexpected usage response: %+v", resp)
	}
}
