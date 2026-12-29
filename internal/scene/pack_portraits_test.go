package scene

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

func savePortraitPNG(t *testing.T, path string, img *image.NRGBA) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
}

func makePortrait(w, h int, faceColor color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 50, B: 90, A: 255})
		}
	}
	// Small face region in upper center (< 40% area).
	for y := 32; y < 56; y++ {
		for x := 64; x < 96; x++ {
			img.SetNRGBA(x, y, faceColor)
		}
	}
	return img
}

func TestDifferenceAndSquareAround(t *testing.T) {
	a := makePortrait(160, 200, color.NRGBA{R: 200, G: 180, B: 160, A: 255})
	b := makePortrait(160, 200, color.NRGBA{R: 250, G: 80, B: 80, A: 255})
	pa := &draw.Pixels{Data: a.Pix, Width: 160, Height: 200, Channels: 4}
	pb := &draw.Pixels{Data: b.Pix, Width: 160, Height: 200, Channels: 4}

	if box := difference(pa, pa); box != nil {
		t.Fatalf("expected nil diff for identical images, got %+v", box)
	}
	box := difference(pa, pb)
	if box == nil {
		t.Fatal("expected non-nil diff box")
	}
	// Face is at (64..96, 32..56), padded by 1 cell (8px) each side => (56..104, 24..64).
	if box.left != 56 || box.top != 24 || box.width != 48 || box.height != 40 {
		t.Fatalf("unexpected diff box: %+v", box)
	}
	sq := squareAround([]pixelBox{*box}, pa)
	if sq[2] <= 0 || sq[0] < 0 || sq[1] < 0 || sq[0]+sq[2] > 160 || sq[1]+sq[2] > 200 {
		t.Fatalf("invalid sticker square: %v", sq)
	}
}

func TestPackPortraitsAndServePatchedWebP(t *testing.T) {
	draw.ClearCache()
	ws := t.TempDir()
	portraits := filepath.Join(ws, "portraits")
	savePortraitPNG(t, filepath.Join(portraits, "neutral.png"), makePortrait(160, 200, color.NRGBA{R: 200, G: 180, B: 160, A: 255}))
	savePortraitPNG(t, filepath.Join(portraits, "happy.png"), makePortrait(160, 200, color.NRGBA{R: 255, G: 100, B: 100, A: 255}))

	res, err := PackPortraits(ws)
	if err != nil {
		t.Fatalf("PackPortraits failed: %v", err)
	}
	if res.Looks != 2 || res.Whole != 0 {
		t.Fatalf("expected 2 packed looks and 0 whole, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(portraits, "bodies", "neutral.png")); err != nil {
		t.Fatalf("expected body file neutral.png: %v", err)
	}
	if _, err := os.Stat(filepath.Join(portraits, "patches", "happy.webp")); err != nil {
		t.Fatalf("expected patch file happy.webp: %v", err)
	}
	manifest := ReadPortraitsManifest(ws)
	if manifest.Placement[""].Sticker == nil {
		t.Fatalf("expected sticker square placement computed, got %+v", manifest.Placement)
	}

	// Re-running is idempotent.
	res2, err := PackPortraits(ws)
	if err != nil {
		t.Fatalf("second PackPortraits failed: %v", err)
	}
	if res2.Looks != 2 || res2.Whole != 0 {
		t.Fatalf("expected idempotent pack result, got %+v", res2)
	}

	// HTTP /kazusa/portrait serves composited WebP for patched look.
	mux := http.NewServeMux()
	RegisterHTTP(mux, HTTPDeps{WorkspaceOf: func(id string) (string, bool) { return ws, id == "char" }})
	req := httptest.NewRequest(http.MethodGet, "/kazusa/portrait?id=char&name=happy", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/webp" {
		t.Fatalf("expected image/webp, got %q", ct)
	}
	img, err := webp.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode served webp: %v", err)
	}
	r, g, b, _ := img.At(80, 44).RGBA()
	if (r>>8) < 200 || (g>>8) > 140 || (b>>8) > 140 {
		t.Fatalf("expected red face pixel in composited portrait, got RGB=(%d,%d,%d)", r>>8, g>>8, b>>8)
	}
}
