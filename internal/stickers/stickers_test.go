package stickers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestStickersAndHTTP(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, "stickers")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "happy.png"), []byte("PNG"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "maid-smile.png"), []byte("PNG"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "stickers.json"), []byte(`{"outfits":{"maid":"a maid dress"},"stickers":{"happy":{"look":"beaming"}}}`), 0o644)

	set := ReadStickers(ws)
	if len(set.Stickers) != 2 || set.Stickers["happy"].Look != "beaming" {
		t.Fatalf("unexpected sticker set: %+v", set)
	}
	if txt := StickerText("Aris", set.Stickers["maid-smile"]); txt != "Aris, smile, in a maid dress" {
		t.Fatalf("unexpected sticker text: %q", txt)
	}
	if len(WornStickers(set, "maid")) != 1 || len(WornStickers(set, "unknown")) != 1 {
		t.Fatalf("unexpected worn stickers fallback")
	}

	mux := http.NewServeMux()
	RegisterHTTP(mux, func(id string) (string, bool) { return ws, id == "aris" })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/sticker?id=aris&name=happy", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("expected 200 image/png, got %d %v", rec.Code, rec.Header())
	}
}
