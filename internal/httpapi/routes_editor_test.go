package httpapi

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWikiEditorAllSixRoutes(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "workspaces")
	wikiDir := filepath.Join(tmp, "wiki")
	bdDir := filepath.Join(tmp, "backdrops", "cafe")
	_ = os.MkdirAll(filepath.Join(wsDir, "kazusa"), 0o755)
	_ = os.MkdirAll(wikiDir, 0o755)
	_ = os.MkdirAll(bdDir, 0o755)

	cfg := config.Config{DataDir: tmp, DefaultProv: "openai", MaxConcurrent: 1}
	st, err := store.Open(filepath.Join(tmp, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "kazusa", Name: "Kazusa"})
	wm := location.NewWorldMap()
	api := NewServer(cfg, st, sim.NewWorld(st), wm, nil, stage.NewManager(st), nil, nil, nil, nil, wikiDir, wsDir)
	h := api.Handler()

	// 1. GET /kazusa/wiki/character
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kazusa/wiki/character?id=kazusa", nil))
	if rec.Code != 200 {
		t.Fatalf("wiki/character expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. POST /kazusa/wiki/memory/save + 409 conflict on stale base
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/wiki/memory/save",
		bytes.NewBufferString(`{"id":"kazusa","text":"likes ramen","base":null}`)))
	if rec.Code != 200 {
		t.Fatalf("memory/save expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var saved map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &saved)
	if saved["hash"] == nil {
		t.Fatalf("expected hash in response: %v", saved)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/wiki/memory/save",
		bytes.NewBufferString(`{"id":"kazusa","text":"overwrite","base":null}`)))
	if rec.Code != 409 {
		t.Fatalf("stale memory/save expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. POST /kazusa/wiki/picture (portrait upload)
	img := image.NewNRGBA(image.Rect(0, 0, 120, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 120; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 100, G: 150, B: 200, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	_ = png.Encode(&pngBuf, img)
	req := httptest.NewRequest(http.MethodPost, "/kazusa/wiki/picture?kind=portrait&owner=kazusa&name=neutral", bytes.NewReader(pngBuf.Bytes()))
	req.Header.Set("Content-Type", "image/png")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("wiki/picture expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. POST /kazusa/wiki/stickers/save (cut sticker from portrait + look)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/wiki/stickers/save",
		bytes.NewBufferString(`{"id":"kazusa","looks":{"wave":"waving"},"cuts":{"wave":{"portrait":"neutral","square":[10,10,80]}}}`)))
	if rec.Code != 200 {
		t.Fatalf("stickers/save expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. POST /kazusa/wiki/picture/remove (portrait — should preserve cut sticker as standalone webp!)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/wiki/picture/remove",
		bytes.NewBufferString(`{"kind":"portrait","owner":"kazusa","name":"neutral"}`)))
	if rec.Code != 200 {
		t.Fatalf("picture/remove expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(wsDir, "kazusa", "stickers", "wave.webp")); err != nil {
		t.Fatalf("expected cut sticker wave.webp preserved after portrait removal: %v", err)
	}

	// 6. GET /kazusa/wiki/backdrops
	_ = os.WriteFile(filepath.Join(bdDir, "day.png"), pngBuf.Bytes(), 0o644)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kazusa/wiki/backdrops", nil))
	if rec.Code != 200 {
		t.Fatalf("wiki/backdrops expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}
