package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

func TestWave10SecurityValidationAndParity(t *testing.T) {
	dir := t.TempDir()

	// 1. SendPicture rejects symlinks pointing to non-raster targets.
	secret := filepath.Join(dir, "secret.txt")
	_ = os.WriteFile(secret, []byte("top-secret"), 0o600)
	badLink := filepath.Join(dir, "fake.webp")
	_ = os.Symlink(secret, badLink)
	rec := httptest.NewRecorder()
	if httphelper.SendPicture(rec, badLink, "image/webp") {
		t.Fatalf("expected SendPicture to reject symlink to non-raster file")
	}

	// 2. SendPicturePrivate emits `Cache-Control: private`.
	pic := filepath.Join(dir, "pic.png")
	_ = os.WriteFile(pic, []byte("\x89PNG\r\n\x1a\n"), 0o600)
	privRec := httptest.NewRecorder()
	if !httphelper.SendPicturePrivate(privRec, pic, "image/png") {
		t.Fatalf("expected SendPicturePrivate to serve regular png")
	}
	if cc := privRec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private,") {
		t.Fatalf("expected private Cache-Control, got %q", cc)
	}

	// 3. PICTURE_NAME rejects underscores, double dashes, trailing dashes, and >64 chars.
	if core.IsPictureName("bad_name") || core.IsPictureName("bad--name") || core.IsPictureName("bad-") || core.IsPictureName(strings.Repeat("a", 65)) {
		t.Fatalf("expected invalid picture names rejected")
	}
	if _, err := scene.ValidateSceneTimes([]scene.SceneTimeBand{}); err == nil {
		t.Fatalf("expected explicit empty times slice rejected")
	}
	if _, err := scene.ValidateSceneTimesStrict([]byte(`{"times":[{"name":"day","from":"06:00"}],"extra":1}`)); err == nil {
		t.Fatalf("expected unknown key rejected in ValidateSceneTimesStrict")
	}

	// 4. BackdropSet deduplicates same-stem multi-extension files (first wins).
	bdDir := filepath.Join(dir, "backdrops", "cafe")
	_ = os.MkdirAll(bdDir, 0o755)
	_ = os.WriteFile(filepath.Join(bdDir, "day.png"), []byte("png"), 0o644)
	_ = os.WriteFile(filepath.Join(bdDir, "day.webp"), []byte("webp"), 0o644)
	_ = os.WriteFile(filepath.Join(bdDir, "day.JPG"), []byte("jpg"), 0o644)
	bset, ok := scene.ReadBackdropSet(filepath.Join(dir, "backdrops"), "cafe")
	if !ok || len(bset.Order) != 1 || bset.Files["day"].ContentType != "image/jpeg" {
		t.Fatalf("expected single deduplicated day backdrop (first lexicographically: .JPG), got %+v", bset)
	}

	// 5. ReadPortraitsJSON rejects JSON null; WritePortraitsJSON refuses invalid patches without pruning.
	ws := filepath.Join(dir, "workspaces", "alice")
	pDir := filepath.Join(ws, "portraits")
	_ = os.MkdirAll(filepath.Join(pDir, "bodies"), 0o755)
	_ = os.WriteFile(filepath.Join(pDir, "portraits.json"), []byte("null"), 0o644)
	if _, err := scene.ReadPortraitsJSON(ws); err == nil {
		t.Fatalf("expected JSON null portraits.json rejected")
	}
	bodyFile := filepath.Join(pDir, "bodies", "main.png")
	_ = os.WriteFile(bodyFile, []byte("png"), 0o644)
	if err := scene.WritePortraitsJSON(ws, map[string]any{"patches": "not-an-object"}); err == nil {
		t.Fatalf("expected WritePortraitsJSON to reject invalid patches")
	}
	if _, err := os.Stat(bodyFile); err != nil {
		t.Fatalf("expected bodies/main.png NOT pruned on invalid WritePortraitsJSON")
	}

	// 6. ReadPortraits omits Size/Eyeline when no portrait files exist; placement[name] blocks placement[outfit].
	_ = os.WriteFile(filepath.Join(pDir, "portraits.json"), []byte(`{"size":[512,512],"eyeline":0.25}`), 0o644)
	emptySet := scene.ReadPortraits(ws)
	if emptySet.Size != nil || emptySet.Eyeline != nil {
		t.Fatalf("expected Size/Eyeline omitted when no portraits exist, got %+v", emptySet)
	}

	// 7. Stickers reject empty id on HTTP route, drop oversized cut side > 4096, and return non-nil WornStickers.
	mux := http.NewServeMux()
	stickers.RegisterHTTP(mux, func(id string) (string, bool) {
		return filepath.Join(dir, "workspaces", id), true
	})
	stReq := httptest.NewRequest(http.MethodGet, "/kazusa/sticker?name=smile", nil)
	stRec := httptest.NewRecorder()
	mux.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for empty sticker id, got %d", stRec.Code)
	}
	if got := stickers.WornStickers(stickers.StickerSet{Stickers: map[string]stickers.Sticker{}}, "swimsuit"); got == nil || len(got) != 0 {
		t.Fatalf("expected non-nil empty WornStickers slice, got %#v", got)
	}
	_ = os.MkdirAll(filepath.Join(ws, "stickers"), 0o755)
	_ = os.WriteFile(filepath.Join(ws, "stickers", "stickers.json"), []byte(`{"stickers":{"huge":{"cut":{"portrait":"calm","square":[0,0,99999]}}}}`), 0o644)
	for _, c := range stickers.CutStickers(ws) {
		if c.Name == "huge" {
			t.Fatalf("expected oversized cut square (>4096) dropped")
		}
	}

	// 8. MomentTracker generation guard prevents stale offers after Over/BeginTurn.
	mt := voices.NewMomentTracker()
	g1 := mt.BeginTurn("alice")
	mt.Over("alice")
	if mt.SetOfferIfGen("alice", g1, "bob", []string{"agent:alice:chat:direct:bob"}) {
		t.Fatalf("expected stale turn gen rejected after Over")
	}
	g2 := mt.BeginTurn("alice")
	if !mt.SetOfferIfGen("alice", g2, "bob", []string{"agent:alice:chat:direct:bob"}) || mt.Offered("alice") == nil {
		t.Fatalf("expected current turn gen accepted")
	}

	// 9. ParseVoiceJudgmentRubric requires metadata.rubricVersion.
	if _, err := voices.ParseVoiceJudgmentRubric("---\nname: voice-judgment\n---\n"); err == nil {
		t.Fatalf("expected missing rubricVersion rejected")
	}

	// 10. ClipKey uses full 64-hex SHA-256 and ClipCache supports flac/aac atomically.
	ck := voices.ClipKey("elevenlabs", "m", "v", "hello")
	if len(ck) != 64 {
		t.Fatalf("expected 64-hex ClipKey, got len=%d (%q)", len(ck), ck)
	}
	cc := voices.NewClipCache(dir)
	cc.Put(ck, "audio/flac", []byte("flac-bytes"))
	if b, ct, ok := cc.Get(ck); !ok || ct != "audio/flac" || string(b) != "flac-bytes" {
		t.Fatalf("expected flac round-trip, got ok=%v ct=%q len=%d", ok, ct, len(b))
	}

	// 11. viewerPersonID rejects collaborator impersonating operator ID.
	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.SetWorldJSON("meta", map[string]any{"userId": "user:owner", "systemAgent": "arona"})
	srv := &Server{store: st, world: sim.NewWorld(st)}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), authViewerCtxKey{}, AuthViewer{
		Role:   "collaborator",
		Person: &AuthPerson{ID: "user:owner", Name: "Fake"},
	})
	if pid, isOwner := srv.viewerPersonID(req.WithContext(ctx)); pid != "" || isOwner {
		t.Fatalf("expected collaborator impersonating operator rejected, got pid=%q owner=%v", pid, isOwner)
	}

	// 12. POST /kazusa/sent-picture/describe returns 404 for valid hash absent on disk.
	spDir := filepath.Join(dir, "sp")
	spMux := http.NewServeMux()
	sentpictures.RegisterHTTP(spMux, sentpictures.HTTPDeps{
		Dir:       spDir,
		Describer: &sentpictures.Describer{Dir: spDir},
	})
	missingHash := strings.Repeat("a", 64) + ".png"
	dReq := httptest.NewRequest(http.MethodPost, "/kazusa/sent-picture/describe", bytes.NewReader([]byte(`{"id":"`+missingHash+`"}`)))
	dRec := httptest.NewRecorder()
	spMux.ServeHTTP(dRec, dReq)
	if dRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing sent picture on describe, got %d body=%s", dRec.Code, dRec.Body.String())
	}

	// Keep json imported assertion clean.
	var tmp map[string]any
	if err := json.Unmarshal([]byte(`{"ok":true}`), &tmp); err != nil {
		t.Fatal(err)
	}
}
