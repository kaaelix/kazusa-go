package clock

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"bytes"
	"testing"
	"time"
)

type memClockStore struct{ rec PersistedRecord; ok bool }

func (s *memClockStore) Load() (PersistedRecord, bool, error) { return s.rec, s.ok, nil }
func (s *memClockStore) Save(rec PersistedRecord) error        { s.rec = rec; s.ok = true; return nil }

func TestClockHoldAdvanceSleepAndHTTP(t *testing.T) {
	wall := int64(1_000_000)
	st := &memClockStore{}
	zero := 0.0
	c, err := New(Options{Store: st, InitialTime: 5000, DefaultSpeed: &zero, NowWallMS: func() int64 { return wall }})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if c.HasRun() {
		t.Fatalf("expected HasRun false initially")
	}
	if _, err := c.Advance(10); err != nil {
		t.Fatal(err)
	}
	if c.Time() != 605_000 || !c.HasRun() {
		t.Fatalf("unexpected time after advance: %d", c.Time())
	}
	if _, err := c.SetHold(Hold{Provider: "openai", Problem: "key", At: 1000}); err != nil {
		t.Fatal(err)
	}
	// Second hold ignored (first reason stays).
	if snap, _ := c.SetHold(Hold{Provider: "anthropic", Problem: "credit", At: 2000}); snap != nil || c.Now().Hold.Problem != "key" {
		t.Fatalf("expected first hold preserved")
	}
	// Setting speed > 0 clears hold.
	if _, err := c.SetSpeed(2); err != nil {
		t.Fatal(err)
	}
	if c.Now().Hold != nil {
		t.Fatalf("expected hold cleared on resume")
	}
	wall += 1000
	if c.Time() != 607_000 {
		t.Fatalf("expected 2x speed delta +2000ms, got %d", c.Time())
	}
	// SleepSim exits cleanly on hurry.
	hurry := make(chan struct{})
	close(hurry)
	ok, err := SleepSim(context.Background(), c, 999999, nil, hurry, 5*time.Millisecond)
	if err != nil || ok {
		t.Fatalf("expected hurry release (false, nil), got %v %v", ok, err)
	}

	mux := http.NewServeMux()
	c.RegisterHTTP(mux, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/clock", bytes.NewBufferString(`{"action":"advance","minutes":5}`)))
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp struct{ Clock State }
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Clock.SimTime != 907_000 {
		t.Fatalf("unexpected HTTP clock time: %+v", resp.Clock)
	}
}
