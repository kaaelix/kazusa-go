package draw

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/KarpelesLab/goavif"
	"github.com/deepteams/webp"
)

func writePNG(t *testing.T, path string, img *image.NRGBA) {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write png: %v", err)
	}
}

func solidNRGBA(w, h int, c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	return img
}

func TestPutOverwritesTransparentPixels(t *testing.T) {
	onto := &Pixels{Data: make([]byte, 4*4*4), Width: 4, Height: 4, Channels: 4}
	for i := 0; i < len(onto.Data); i += 4 {
		onto.Data[i], onto.Data[i+1], onto.Data[i+2], onto.Data[i+3] = 255, 0, 0, 255
	}
	from := &Pixels{Data: make([]byte, 2*2*4), Width: 2, Height: 2, Channels: 4}
	// Transparent pixels must overwrite red pixels (no alpha blending).
	Put(from, onto, 1, 1)

	off := (1*4 + 1) * 4
	if onto.Data[off+3] != 0 || onto.Data[off] != 0 {
		t.Fatalf("expected transparent overwrite at (1,1), got RGBA=%v", onto.Data[off:off+4])
	}
	// Neighbor stays red.
	if onto.Data[0] != 255 || onto.Data[3] != 255 {
		t.Fatalf("expected (0,0) unchanged, got RGBA=%v", onto.Data[0:4])
	}
}

func TestPictureBytesPatchAndCutWebP(t *testing.T) {
	ClearCache()
	dir := t.TempDir()
	baseFile := filepath.Join(dir, "base.png")
	patchFile := filepath.Join(dir, "patch.png")

	writePNG(t, baseFile, solidNRGBA(400, 400, color.NRGBA{R: 40, G: 80, B: 200, A: 255}))
	writePNG(t, patchFile, solidNRGBA(40, 40, color.NRGBA{R: 250, G: 50, B: 50, A: 255}))

	src := PictureSource{
		File:        baseFile,
		ContentType: "image/webp",
		Modified:    12345,
		Patch:       &PatchSource{File: patchFile, At: [2]int{100, 100}},
	}
	if !IsDrawn(src) {
		t.Fatal("expected IsDrawn=true for patched picture")
	}
	out, ok := PictureBytes(src)
	if !ok {
		t.Fatal("expected PictureBytes to succeed")
	}
	if len(out) < 12 || string(out[:4]) != "RIFF" || string(out[8:12]) != "WEBP" {
		t.Fatalf("expected WebP output, got %d bytes header=%q", len(out), string(out[:min(12, len(out))]))
	}
	decoded, err := webp.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("decode webp: %v", err)
	}
	if decoded.Bounds().Dx() != 400 || decoded.Bounds().Dy() != 400 {
		t.Fatalf("unexpected decoded bounds: %v", decoded.Bounds())
	}
	r, g, b, _ := decoded.At(120, 120).RGBA()
	if (r>>8) < 200 || (g>>8) > 100 || (b>>8) > 100 {
		t.Fatalf("expected red patch at (120,120), got RGB=(%d,%d,%d)", r>>8, g>>8, b>>8)
	}

	// Cut square larger than StickerPx resizes down to 256x256.
	cut := [3]int{-20, -20, 320}
	cutSrc := PictureSource{File: baseFile, ContentType: "image/webp", Modified: 12345, Cut: &cut}
	cutOut, ok := PictureBytes(cutSrc)
	if !ok {
		t.Fatal("expected cut PictureBytes to succeed")
	}
	cutImg, err := webp.Decode(bytes.NewReader(cutOut))
	if err != nil {
		t.Fatalf("decode cut webp: %v", err)
	}
	if cutImg.Bounds().Dx() != StickerPx || cutImg.Bounds().Dy() != StickerPx {
		t.Fatalf("expected %dx%d cut sticker, got %v", StickerPx, StickerPx, cutImg.Bounds())
	}
	// Out-of-bounds top-left pixel stays transparent.
	_, _, _, a := cutImg.At(0, 0).RGBA()
	if a > 3000 {
		t.Fatalf("expected transparent corner past edge, got alpha=%d", a>>8)
	}
}

func TestIsStillDetectsAPNG(t *testing.T) {
	// Minimal fake PNG header with acTL before IDAT.
	apng := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x08acTL12345678\x00\x00\x00\x00IDAT")
	if IsStill(apng) {
		t.Fatal("expected APNG with acTL before IDAT to return IsStill=false")
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, solidNRGBA(8, 8, color.NRGBA{R: 1, G: 2, B: 3, A: 255}))
	if !IsStill(buf.Bytes()) {
		t.Fatal("expected normal PNG to return IsStill=true")
	}
}

func TestAVIFPureGoDecodeAndLanczos3(t *testing.T) {
	src := solidNRGBA(32, 32, color.NRGBA{R: 20, G: 120, B: 220, A: 255})
	var avifBuf bytes.Buffer
	if err := goavif.Encode(&avifBuf, src, nil); err != nil {
		t.Fatalf("encode avif: %v", err)
	}
	pixels, ok := DecodePixels(avifBuf.Bytes())
	if !ok {
		t.Fatal("expected DecodePixels to decode pure-Go AVIF")
	}
	if pixels.Width != 32 || pixels.Height != 32 {
		t.Fatalf("expected 32x32 AVIF, got %dx%d", pixels.Width, pixels.Height)
	}
	if !IsStill(avifBuf.Bytes()) {
		t.Fatal("expected still AVIF to return IsStill=true")
	}
	resized := Resize(pixels, 16, 16)
	if resized.Width != 16 || resized.Height != 16 {
		t.Fatalf("expected 16x16 Lanczos3 output, got %dx%d", resized.Width, resized.Height)
	}
	// Color should stay close to (20, 120, 220).
	r, g, b := int(resized.Data[0]), int(resized.Data[1]), int(resized.Data[2])
	if r > 60 || g < 80 || g > 160 || b < 180 {
		t.Fatalf("unexpected Lanczos3 color after AVIF roundtrip: RGB=(%d,%d,%d)", r, g, b)
	}
}
