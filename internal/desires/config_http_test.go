package desires

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateConfigAndHTTP(t *testing.T) {
	if err := ValidateConfig(DefaultConfig()); err != nil {
		t.Fatalf("expected default config valid, got %v", err)
	}
	badPartition := DefaultConfig()
	badPartition.States = []StateBand{{Name: "low", Min: 10, Level: 20}, {Name: "high", Min: 50, Level: 40}}
	badPartition.Initial = "low"
	if err := ValidateConfig(badPartition); err == nil {
		t.Fatalf("expected partition error")
	}
	badInit := DefaultConfig()
	badInit.Initial = "ok"
	if err := ValidateConfig(badInit); err == nil {
		t.Fatalf("expected unknown initial error")
	}
	badDup := DefaultConfig()
	badDup.Catalog = []DesireDef{{Name: "energy", Description: "a", Drain: 1}, {Name: "energy", Description: "b", Drain: 2}}
	if err := ValidateConfig(badDup); err == nil {
		t.Fatalf("expected duplicate desire error")
	}

	var notified string
	svc := &Service{
		Config: DefaultConfig(),
		Cast:   func() []string { return []string{"alice"} },
		Entries: func() map[string]DesireRecord {
			return map[string]DesireRecord{
				"alice": {AnchorAt: 1, Levels: map[string]float64{"energy": 80}},
				"bob":   {AnchorAt: 1, Levels: map[string]float64{"energy": 20}},
			}
		},
	}
	svc.OnChange(func(id string, _ DesireRecord) { notified = id })
	svc.Notify("alice", DesireRecord{})
	if notified != "alice" {
		t.Fatalf("expected listener notified for alice")
	}

	mux := http.NewServeMux()
	svc.RegisterHTTP(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/desires", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var resp DesiresResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Records) != 1 || resp.Records["alice"].Levels["energy"] != 80 {
		t.Fatalf("unexpected desires HTTP response: %+v", resp)
	}
}
