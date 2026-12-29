package scene

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSceneBackdropsPortraitsPatchesAndHTTP(t *testing.T) {
	lib := t.TempDir()
	setDir := filepath.Join(lib, "room")
	_ = os.MkdirAll(setDir, 0o755)
	_ = os.WriteFile(filepath.Join(setDir, "backdrops.json"), []byte(`{"states":{"rain":"raining"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(setDir, "rain-day.png"), []byte{0x89, 'P', 'N', 'G'}, 0o644)
	bl := ReadBackdrops(lib)
	if len(bl.Order) != 1 || bl.Order[0] != "room" {
		t.Fatalf("expected room backdrop set, got %+v", bl)
	}
	wire := BackdropsOnWire(bl)
	if wire["room"] == nil {
		t.Fatalf("expected room on wire, got %+v", wire)
	}

	ws := t.TempDir()
	pdir := PortraitsDir(ws)
	_ = os.MkdirAll(filepath.Join(pdir, "bodies"), 0o755)
	_ = os.MkdirAll(filepath.Join(pdir, "patches"), 0o755)
	_ = os.MkdirAll(filepath.Join(ws, "stickers"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "stickers", "stickers.json"), []byte(`{"outfits":{"gym":"gym clothes"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(pdir, "neutral.png"), []byte{1, 2}, 0o644)
	_ = os.WriteFile(filepath.Join(pdir, "bodies", "base.webp"), []byte{1, 2}, 0o644)
	_ = os.WriteFile(filepath.Join(pdir, "bodies", "unused.webp"), []byte{1, 2}, 0o644)
	_ = os.WriteFile(filepath.Join(pdir, "patches", "gym-happy.webp"), []byte{1, 2}, 0o644)
	_ = WritePortraitsJSON(ws, map[string]any{
		"patches": map[string]any{
			"gym-happy": map[string]any{"on": "base", "at": []int{10, 20}},
		},
	})
	if _, err := os.Stat(filepath.Join(pdir, "bodies", "unused.webp")); !os.IsNotExist(err) {
		t.Fatal("expected unused body pruned by WritePortraitsJSON")
	}

	pset := ReadPortraits(ws)
	if pset.Default != "neutral" || len(pset.Order) != 2 || pset.Portraits["gym-happy"].Outfit != "gym" {
		t.Fatalf("unexpected portrait set: %+v", pset)
	}
	if u := DefaultPortraitURL("kazusa", ws); !strings.HasPrefix(u, "/kazusa/portrait?id=kazusa&name=neutral&v=") {
		t.Fatalf("unexpected default portrait URL: %s", u)
	}

	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{
		BackdropsDir: lib,
		WorkspaceOf:  func(id string) (string, bool) { return ws, id == "kazusa" },
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/portraits?id=kazusa", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "gym-happy") {
		t.Fatalf("portraits route failed: %d %s", rec.Code, rec.Body.String())
	}
	bdRec := httptest.NewRecorder()
	mux.ServeHTTP(bdRec, httptest.NewRequest("GET", "/kazusa/backdrop?set=room&name=rain-day", nil))
	if bdRec.Code != 200 || bdRec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("backdrop route failed: %d %s", bdRec.Code, bdRec.Header().Get("Content-Type"))
	}
}
