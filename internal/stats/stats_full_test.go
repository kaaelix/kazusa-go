package stats

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStatsCatalogFullAndHTTP(t *testing.T) {
	catPath := filepath.Join(t.TempDir(), "shared", "stats.json")
	var warned []string
	cf := NewCatalogFile(catPath, func(msg string) { warned = append(warned, msg) })
	if len(cf.Read()) != 0 || !cf.Readable() {
		t.Fatal("missing catalog should be empty and readable")
	}

	_ = os.MkdirAll(filepath.Dir(catPath), 0o755)
	_ = os.WriteFile(catPath, []byte(`[{"name":"old","on":"player"},{"name":"energy","description":"stamina","on":"character","shown":"everyone","changedBy":"character","kind":"number","min":0,"max":10,"initial":5,"bands":[{"name":"tired","min":0},{"name":"fresh","min":6}]}]`), 0o644)
	cat := cf.Read()
	if len(cat) != 1 || cat[0].Name != "energy" || len(warned) != 1 {
		t.Fatalf("expected player stat dropped with warning, got cat=%+v warned=%+v", cat, warned)
	}

	ch := OwnChanges(cat, nil, map[string]any{"energy": "up"})
	if len(ch) != 1 || ch[0].Value != float64(6) {
		t.Fatalf("expected energy moved up by step 1 to 6, got %+v", ch)
	}

	txt := StatsTextFull(StatsView{
		Catalog: cat,
		Record:  &FullRecord{Own: map[string]StatEntry{"energy": {Value: float64(8)}}},
		Present: []PresentPerson{{Label: "Bob", Catalog: cat, Record: &FullRecord{Own: map[string]StatEntry{"energy": {Value: float64(1)}}}}},
	})
	if !strings.Contains(txt, "energy: fresh") || !strings.Contains(txt, "Bob: energy: tired") {
		t.Fatalf("unexpected stats text:\n%s", txt)
	}

	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{
		Cast:    func() []string { return []string{"kazusa"} },
		Catalog: cf.Read,
		Records: func() map[string]FullRecord { return map[string]FullRecord{} },
		SaveCatalog: func(_ []StatDef, base string) error {
			if base != CatalogRevision(cf.Read()) {
				return ErrStaleCatalog
			}
			return nil
		},
		SetValue: func(string, string, string, any, string) error { return nil },
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/stats/catalog", strings.NewReader(`{"catalog":[],"base":"wrong"}`)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 on stale catalog base, got %d", rec.Code)
	}
}
