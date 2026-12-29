package stickers

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/deepteams/webp"
	"github.com/f1yingbanana/kazusa-go/internal/draw"
)

func TestCutStickersAndHTTPServeWebP(t *testing.T) {
	draw.ClearCache()
	ws := t.TempDir()
	portraits := filepath.Join(ws, "portraits")
	stickersDir := filepath.Join(ws, "stickers")
	if err := os.MkdirAll(portraits, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stickersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	img := image.NewNRGBA(image.Rect(0, 0, 200, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 200; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 30, G: 180, B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(portraits, "calm.png"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{"stickers":{"wave":{"look":"waving","cut":{"portrait":"calm","square":[20,20,100]}}}}`
	if err := os.WriteFile(filepath.Join(stickersDir, "stickers.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	set := ReadStickers(ws)
	st, ok := set.Stickers["wave"]
	if !ok {
		t.Fatalf("expected cut sticker 'wave' in set: %+v", set.Stickers)
	}
	if st.Cut == nil || st.Look != "waving" || st.ContentType != "image/webp" {
		t.Fatalf("unexpected cut sticker metadata: %+v", st)
	}

	mux := http.NewServeMux()
	RegisterHTTP(mux, func(id string) (string, bool) { return ws, id == "char" })
	req := httptest.NewRequest(http.MethodGet, "/kazusa/sticker?id=char&name=wave", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/webp" {
		t.Fatalf("expected image/webp, got %q", ct)
	}
	decoded, err := webp.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode cut sticker webp: %v", err)
	}
	if decoded.Bounds().Dx() != 100 || decoded.Bounds().Dy() != 100 {
		t.Fatalf("expected 100x100 cut sticker, got %v", decoded.Bounds())
	}
}
